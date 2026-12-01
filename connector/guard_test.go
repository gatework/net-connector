package connector_test

import (
	"context"
	"errors"
	"io"
	"sync"
	"testing"
	"time"

	"github.com/gatework/expect/record"
	"github.com/gatework/net-connector/connector"
	"github.com/gatework/net-connector/connectortest"
	"github.com/gatework/net-connector/terminal"
	"github.com/gatework/net-connector/transport"
	"github.com/gatework/net-connector/vendors"
	"github.com/gatework/netops/change"
	"github.com/gatework/netops/credential"
	"github.com/gatework/netops/device"
	"github.com/gatework/netops/failure"
	"github.com/gatework/netops/secret"
)

type events struct {
	mu  sync.Mutex
	got []terminal.Event
}

func (e *events) Observe(_ device.Device, ev terminal.Event) {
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
		Recorder:    record.Disabled(),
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
	o.Identity, o.Hooks = connector.IdentityEnforce, []connector.Hooks{connector.ObserverHooks(ev)}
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
	if len(ev.got) != 2 || ev.got[0].Command != "screen-length disable" || ev.got[1].Command != "display clock" || ev.got[1].Bytes == 0 {
		t.Errorf("events = %+v", ev.got)
	}
}

// A truncated prompt hostname matches the inventory name.
func TestIdentityPrefix(t *testing.T) {
	t.Parallel()
	o := options(t, connectortest.NewDialer(t, append(append([]step{}, h3cLogin...),
		reply("clock protocol none\n", "clock protocol none\r\n<core-1>"), connectortest.Hangup("quit\n"))))
	o.Identity = connector.IdentityEnforce
	d, _ := connector.NewDialer(o)
	dv := dev("h3c")
	dv.Name = "CORE-1.dc1.example.net"
	opErr, closeErr := d.Open(t.Context(), dv, func(ctx context.Context, s *connector.Session) error {
		return s.Write(ctx, change.Command{Text: "clock protocol none"})
	})
	if code(opErr) == failure.CodeDrifted || closeErr != nil {
		t.Fatal(opErr, closeErr)
	}
}

type refusing struct{ code failure.Code }

func (r refusing) Dial(context.Context, transport.Target, transport.Auth, transport.Window) (io.ReadWriteCloser, error) {
	return nil, failure.New(r.code, "refused")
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
	o := options(t, connectortest.NewDialer(t, script, script))
	var closes int
	o.Hooks = []connector.Hooks{{OnClose: func(context.Context, *connector.Session) { closes++ }}}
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

func connectortestDialer(t *testing.T, script []step) transport.Dialer {
	t.Helper()
	return connectortest.NewDialer(t, script)
}
