package connector_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gatework/net-connector/connector"
	"github.com/gatework/net-connector/connectortest"
	"github.com/gatework/net-connector/driver"
	"github.com/gatework/net-connector/terminal"
	"github.com/gatework/net-connector/transport"
	"github.com/gatework/net-connector/vendors"
	"github.com/gatework/netops/v2/change"
	"github.com/gatework/netops/v2/credential"
	"github.com/gatework/netops/v2/failure"
	"github.com/gatework/netops/v2/secret"
)

type events struct {
	mu  sync.Mutex
	got []connector.Event
}

func (e *events) Observe(_ context.Context, ev connector.Event) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.got = append(e.got, ev)
}

func options(t *testing.T, tr transport.Dialer) connector.Options {
	t.Helper()
	return connector.Options{
		Registry:    vendors.Builtin(),
		Credentials: credential.Static{Username: "admin", Password: secret.New("s3cret")},
		Transport:   tr,
		Timeout:     2 * time.Second,
	}
}

// A device whose hostname is not the inventory name refuses changes
// before sending them, and still answers reads.
func TestIdentityEnforce(t *testing.T) {
	t.Parallel()
	script := append(append([]step{}, h3cLogin...),
		reply("display clock\n", "display clock\r\n08:00:00 UTC Fri 11/21/2026\r\n<core-1>"),
		connectortest.Hangup("quit\n"))
	ev := &events{}
	o := options(t, connectortest.NewDialer(t, script))
	o.Observe = ev.Observe
	d, err := connector.NewDialer(o)
	if err != nil {
		t.Fatal(err)
	}
	dv := dev("h3c")
	dv.Name = "core-2"
	opErr, closeErr := d.Open(t.Context(), dv, func(ctx context.Context, s *connector.Session) error {
		if err := s.Write(ctx, change.Command{Text: "sysname x"}); code(err) != failure.CodeDrifted || failure.Reason(err) != "identity_mismatch" {
			t.Errorf("write: %v", err)
		}
		_, err := s.Show(ctx, "display clock")
		return err
	})
	if opErr != nil || closeErr != nil {
		t.Fatal(opErr, closeErr)
	}
	ev.mu.Lock()
	defer ev.mu.Unlock()
	var commands []connector.Event
	for _, e := range ev.got {
		if e.Terminal.Kind == terminal.CommandDone {
			commands = append(commands, e)
		}
	}
	if len(commands) != 2 || commands[0].Op != connector.OpLogin || commands[1].Op != connector.OpCommand || commands[1].Terminal.Bytes == 0 {
		t.Errorf("events = %+v", commands)
	}
}

func TestSession_GuardMasksUnknownRole(t *testing.T) {
	t.Parallel()
	const role = "unknown status line"
	const prompt = "admin@fw-1(" + role + ")> "
	script := []step{send(prompt), reply("set cli pager off\n", "\r\n"+prompt)}
	err := open(t, "palo_alto", script, func(ctx context.Context, s *connector.Session) error {
		return s.Write(ctx, change.Command{Text: "set unit"})
	})
	if code(err) != failure.CodeUnsupported || failure.Reason(err) != "ha_unknown" || strings.Contains(err.Error(), role) {
		t.Fatalf("unrecognized HA state = %v", err)
	}
}

func TestAbortPreservesTransientRoleLoss(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		const active = "\r\nadmin@fw(active)> "
		script := []step{
			send(active), reply("set cli pager off\n", active),
			reply("show system info\n", ""),
			reply("\x03", "\r\nadmin@fw(passive)> "+active),
			reply("show clock\n", "12:00:00"+active),
		}
		err := open(t, "palo_alto", script, func(ctx context.Context, s *connector.Session) error {
			if !s.State().Writable {
				t.Fatal("expected writable session before recovery")
			}
			r, err := s.Run(ctx, terminal.Command{Text: "show system info", Idle: time.Second})
			if !r.Sent || failure.Reason(err) != string(terminal.ReasonStalled) || !s.Healthy() {
				t.Fatalf("recovery: sent=%t healthy=%t err=%v", r.Sent, s.Healthy(), err)
			}
			if state := s.State(); state.Role != "active" || state.Writable {
				t.Errorf("lost role change during recovery: %+v", state)
			} else if err := s.Write(ctx, change.Command{Text: "set unit"}); code(err) != failure.CodeUnsupported {
				t.Errorf("write after recovery: %v", err)
			}
			_, err = s.Show(ctx, "show clock")
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
	})
}

type abbreviatedHost struct{ driver.Driver }

func (abbreviatedHost) PromptTruncation() (int, *regexp.Regexp) {
	return 6, regexp.MustCompile(`(?m)^System: (?P<host>[^\s]+)\r?$`)
}

func TestIdentityEnforcePromptEvidence(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		test, request, banner string
		declared, allowed     bool
	}{
		{"exact", "CORE-1", "", false, true},
		{"longer number", "core-10", "", false, false},
		{"unconfirmed prefix", "core-1.dc1", "", false, false},
		{"empty inventory", "", "", false, false},
		{"no platform rule", "core-1.dc1", "System: core-1.dc1\r\n", false, false},
		{"no banner proof", "core-1.dc1", "", true, false},
		{"wrong identity", "core-1.dc1", "System: core-1.dc2\r\n", true, false},
		{"ambiguous", "core-1.dc1", "System: core-1.dc1\r\nSystem: core-1.dc2\r\n", true, false},
		{"corroborated", "CORE-1.dc1", "System: core-1.dc1\r\n", true, true},
	} {
		t.Run(tc.test, func(t *testing.T) {
			t.Parallel()
			script := []step{send(tc.banner + "<core-1>"), reply("screen-length disable\n", "\r\n<core-1>")}
			if tc.allowed {
				script = append(script, reply("clock protocol none\n", "\r\n<core-1>"))
			}
			script = append(script, connectortest.Hangup("quit\n"))
			o := options(t, connectortest.NewDialer(t, script))

			if tc.declared {
				base, err := o.Registry.Lookup("h3c")
				if err != nil {
					t.Fatal(err)
				}
				o.Registry, err = driver.NewRegistry(abbreviatedHost{base})
				if err != nil {
					t.Fatal(err)
				}
			}
			d, err := connector.NewDialer(o)
			if err != nil {
				t.Fatal(err)
			}
			dv := dev("h3c")
			dv.Name = tc.request
			opErr, closeErr := d.Open(t.Context(), dv, func(ctx context.Context, s *connector.Session) error {
				return s.Write(ctx, change.Command{Text: "clock protocol none"})
			})
			if closeErr != nil || tc.allowed && opErr != nil || !tc.allowed && failure.Reason(opErr) != "identity_mismatch" {
				t.Fatal(opErr, closeErr)
			}
		})
	}
}

func TestIdentityEnforceHostlessPrompt(t *testing.T) {
	t.Parallel()
	o := options(t, connectortest.NewDialer(t, []step{send(">> Main# ")}))

	d, err := connector.NewDialer(o)
	if err != nil {
		t.Fatal(err)
	}
	dv := dev("radware")
	dv.Name = "lb"
	opErr, closeErr := d.Open(t.Context(), dv, func(ctx context.Context, s *connector.Session) error {
		return s.Write(ctx, change.Command{Text: "change"})
	})
	if closeErr != nil || failure.Reason(opErr) != "identity_mismatch" {
		t.Fatal(opErr, closeErr)
	}
}

func TestDialerOwnsOptions(t *testing.T) {
	t.Parallel()
	script := append(append([]step{}, h3cLogin...),
		reply("display clock\n", "display clock\r\n08:00 UTC\r\n<core-1>"), connectortest.Hangup("quit\n"))
	o := options(t, connectortest.NewDialer(t, script))
	o.Preparation = map[string][]string{"h3c": {"display clock"}}
	o.Policies = []connector.Policy{func(context.Context, connector.Check) error { return nil }}
	d, err := connector.NewDialer(o)
	if err != nil {
		t.Fatal(err)
	}
	o.Preparation["h3c"][0] = "display version"
	delete(o.Preparation, "h3c")
	o.Policies[0] = func(context.Context, connector.Check) error { return errPolicy }
	opErr, closeErr := d.Open(t.Context(), dev("h3c"), func(context.Context, *connector.Session) error { return nil })
	if opErr != nil || closeErr != nil {
		t.Fatal(opErr, closeErr)
	}
}

type refusing struct{ code failure.Code }

func (r refusing) Dial(context.Context, transport.Target, transport.Auth, transport.Window) (transport.Connection, error) {
	return transport.Connection{}, failure.New(r.code, "refused")
}

func TestFallback(t *testing.T) {
	t.Parallel()
	telnet := connectortest.NewDialer(t, append(append([]step{}, h3cLogin...), connectortest.Hangup("quit\n")))
	o := options(t, transport.Fallback{Primary: refusing{failure.CodeUnreachable}, Secondary: telnet})
	d, _ := connector.NewDialer(o)
	if opErr, closeErr := d.Open(t.Context(), dev("h3c"), func(context.Context, *connector.Session) error { return nil }); opErr != nil || closeErr != nil {
		t.Fatal(opErr, closeErr)
	}
	// An authentication failure never falls back.
	f := transport.Fallback{Primary: refusing{failure.CodeAuth}, Secondary: connectortest.NewDialer(t)}
	if _, err := f.Dial(t.Context(), transport.Target{}, transport.Auth{}, transport.Window{}); code(err) != failure.CodeAuth {
		t.Fatalf("auth: %v", err)
	}
}

func TestPerDevice(t *testing.T) {
	t.Parallel()
	script := append(append([]step{}, h3cLogin...), connectortest.Hangup("quit\n"))
	// Two ordinary disconnect causes still count as a clean close.
	o := options(t, closeFaultDialer{connectortest.NewDialer(t, script, script), errors.Join(io.EOF, io.ErrClosedPipe)})
	var closes int
	o.Observe = func(_ context.Context, ev connector.Event) {
		if ev.Kind == connector.SessionClosed {
			closes++
		}
	}
	o.PerDevice = 1
	d, _ := connector.NewDialer(o)
	s, err := d.Dial(t.Context(), dev("h3c"))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	if _, err := d.Dial(ctx, dev("h3c")); code(err) != failure.CodeBusy || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("second session: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	op, closeErr := d.Open(t.Context(), dev("h3c"), func(ctx context.Context, second *connector.Session) error {
		if err := s.CloseContext(ctx); err != nil {
			return err
		}
		wait, cancel := context.WithTimeout(ctx, 10*time.Millisecond)
		defer cancel()
		if _, err := d.Dial(wait, dev("h3c")); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("old session released the new session's slot: %v", err)
		}
		return second.CloseContext(ctx)
	})
	if op != nil || closeErr != nil || closes != 2 {
		t.Fatalf("close: operation %v, close %v, hooks %d", op, closeErr, closes)
	}
}

type closeFaultDialer struct {
	transport.Dialer
	cause error
}

func (d closeFaultDialer) Dial(ctx context.Context, target transport.Target, auth transport.Auth, window transport.Window) (transport.Connection, error) {
	stream, err := d.Dialer.Dial(ctx, target, auth, window)
	if err != nil {
		return transport.Connection{}, err
	}
	stream.Stream = closeFaultStream{stream.Stream, d.cause}
	return stream, nil
}

type closeFaultStream struct {
	io.ReadWriteCloser
	cause error
}

func (s closeFaultStream) Close() error { return errors.Join(s.ReadWriteCloser.Close(), s.cause) }

type closeFaultSink struct{ cause error }

func (closeFaultSink) Received([]byte) error { return nil }
func (closeFaultSink) Sent([]byte) error     { return nil }
func (s closeFaultSink) Close() error        { return s.cause }

func TestOpenRequiredRecorderClose(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name      string
		transport error
		sink      error
	}{
		{"sink EOF", nil, io.EOF},
		{"sink closed pipe after disconnect", errors.Join(io.EOF, io.ErrClosedPipe), io.ErrClosedPipe},
		{"sink EOF with transport failure", errPolicy, io.EOF},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			script := append(append([]step{}, h3cLogin...), connectortest.Hangup("quit\n"))
			o := options(t, closeFaultDialer{connectortest.NewDialer(t, script), tt.transport})
			sinkErr := fmt.Errorf("private sink: %w", tt.sink)
			o.Recorder = func(label string) (terminal.Recording, error) {
				if label != dev("h3c").Label() {
					t.Fatalf("unexpected recording label %q", label)
				}
				return closeFaultSink{sinkErr}, nil
			}
			d, err := connector.NewDialer(o)
			if err != nil {
				t.Fatal(err)
			}
			opErr, closeErr := d.Open(t.Context(), dev("h3c"), func(context.Context, *connector.Session) error { return nil })
			if opErr != nil || code(closeErr) != failure.CodeClosed || !errors.Is(closeErr, sinkErr) ||
				strings.Contains(closeErr.Error(), "private sink") {
				t.Fatalf("operation %v, close %v, want required sink error", opErr, closeErr)
			}
			if errors.Is(tt.transport, errPolicy) && !errors.Is(closeErr, errPolicy) {
				t.Fatalf("lost transport failure: %v", closeErr)
			}
		})
	}
}

func TestOpenCallbackCloseReleasesOnlyItsSlot(t *testing.T) {
	t.Parallel()
	script := append(append([]step{}, h3cLogin...), connectortest.Hangup("quit\n"))
	closeFault := errors.New("stream close failed")
	// Device hangup is benign, but the independent cleanup fault must survive.
	o := options(t, closeFaultDialer{connectortest.NewDialer(t, script, script), errors.Join(io.EOF, closeFault)})
	var closes atomic.Int32
	o.Observe = func(_ context.Context, ev connector.Event) {
		if ev.Kind == connector.SessionClosed {
			closes.Add(1)
		}
	}
	o.PerDevice = 1
	d, err := connector.NewDialer(o)
	if err != nil {
		t.Fatal(err)
	}
	var first, second *connector.Session
	var innerClose error
	dv := dev("h3c")
	opFault := errors.New("operation failed")
	opErr, closeErr := d.Open(t.Context(), dv, func(ctx context.Context, s *connector.Session) error {
		first = s
		innerClose = s.CloseContext(ctx)
		second, err = d.Dial(ctx, dv)
		if err != nil {
			return err
		}
		return opFault
	})
	if !errors.Is(opErr, opFault) || !errors.Is(closeErr, closeFault) || !errors.Is(closeErr, innerClose) || closes.Load() != 1 {
		t.Fatalf("operation=%v inner=%v outer=%v close hooks=%d", opErr, innerClose, closeErr, closes.Load())
	}
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			if err := first.Close(); !errors.Is(err, innerClose) {
				t.Errorf("repeat close = %v", err)
			}
		})
	}
	wg.Wait()
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	if _, err := d.Dial(ctx, dv); code(err) != failure.CodeBusy || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("second session lost its slot: %v", err)
	}
	if err := second.Close(); !errors.Is(err, closeFault) || closes.Load() != 2 {
		t.Fatalf("second close=%v hooks=%d", err, closes.Load())
	}
}

func connectortestDialer(t *testing.T, script []step) transport.Dialer {
	t.Helper()
	return connectortest.NewDialer(t, script)
}
