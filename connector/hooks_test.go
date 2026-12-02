package connector_test

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"

	"github.com/gatework/net-connector/connector"
	"github.com/gatework/net-connector/connectortest"
	"github.com/gatework/net-connector/terminal"
	"github.com/gatework/netops/change"
	"github.com/gatework/netops/device"
	"github.com/gatework/netops/failure"
)

// journal records hook calls in order.
type journal struct {
	mu   sync.Mutex
	seen []string
}

func (j *journal) add(s string) {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.seen = append(j.seen, s)
}

func (j *journal) get() []string {
	j.mu.Lock()
	defer j.mu.Unlock()
	return append([]string(nil), j.seen...)
}

func (j *journal) hooks(name string) connector.Hooks {
	return connector.Hooks{
		OnOpen:  func(context.Context, *connector.Session) error { j.add(name + ":open"); return nil },
		OnClose: func(context.Context, *connector.Session) { j.add(name + ":close") },
		Before: func(_ context.Context, op connector.Operation) error {
			j.add(name + ":before:" + string(op.Kind))
			return nil
		},
		After: func(_ context.Context, op connector.Operation, out connector.Outcome) {
			j.add(name + ":after:" + string(op.Kind) + ":" + string(out.Code) + ":" + out.Reason)
		},
	}
}

var errPolicy = errors.New("change window closed")

func hooked(t *testing.T, script []step, hooks ...connector.Hooks) *connector.Dialer {
	t.Helper()
	o := options(t, connectortest.NewDialer(t, script))
	o.Hooks = hooks
	d, err := connector.NewDialer(o)
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func TestHooksOrderAndOutcomes(t *testing.T) {
	t.Parallel()
	j := &journal{}
	script := append(append([]step{}, h3cLogin...),
		reply("display clock\n", "display clock\r\n08:00:00 UTC\r\n<core-1>"),
		reply("sysname\n", "sysname\r\n      ^\r\n % Incomplete command found at '^' position.\r\n<core-1>"),
		connectortest.Hangup("quit\n"))
	d := hooked(t, script, j.hooks("a"), j.hooks("b"))
	opErr, closeErr := d.Open(t.Context(), dev("h3c"), func(ctx context.Context, s *connector.Session) error {
		if _, err := s.Show(ctx, "display clock"); err != nil {
			return err
		}
		if err := s.Write(ctx, change.Command{Text: "sysname"}); code(err) != failure.CodeRejected {
			t.Errorf("write: %v", err)
		}
		return nil
	})
	if opErr != nil || closeErr != nil {
		t.Fatal(opErr, closeErr)
	}
	want := []string{
		"a:before:login", "b:before:login", "b:after:login::", "a:after:login::",
		"a:open", "b:open",
		"a:before:command", "b:before:command", "b:after:command::", "a:after:command::",
		"a:before:write", "b:before:write", "b:after:write:rejected:incomplete_command", "a:after:write:rejected:incomplete_command",
		"b:close", "a:close",
		"b:after:logout::", "a:after:logout::",
	}
	if got := j.get(); strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("hook calls:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

// A vetoed operation sends nothing and the session stays usable; After
// still sees the veto.
func TestHookVetoesWrite(t *testing.T) {
	t.Parallel()
	var after connector.Outcome
	veto := connector.Hooks{
		Before: func(_ context.Context, op connector.Operation) error {
			if op.Kind == connector.OpWrite {
				return errPolicy
			}
			return nil
		},
		After: func(_ context.Context, op connector.Operation, out connector.Outcome) {
			if op.Kind == connector.OpWrite {
				after = out
			}
		},
	}
	script := append(append([]step{}, h3cLogin...),
		reply("display clock\n", "display clock\r\n08:00:00 UTC\r\n<core-1>"),
		connectortest.Hangup("quit\n"))
	d := hooked(t, script, veto)
	opErr, closeErr := d.Open(t.Context(), dev("h3c"), func(ctx context.Context, s *connector.Session) error {
		err := s.Write(ctx, change.Command{Text: "undo ntp-service enable"})
		if code(err) != failure.CodeInvalid || failure.Reason(err) != "vetoed" || !errors.Is(err, errPolicy) {
			t.Errorf("write: %v", err)
		}
		_, err = s.Show(ctx, "display clock")
		return err
	})
	if opErr != nil || closeErr != nil {
		t.Fatal(opErr, closeErr)
	}
	if after.Reason != "vetoed" {
		t.Errorf("after = %+v", after)
	}
}

// Pause Apply before its first terminal call, when the terminal receive slot
// is free. Only the owner of the entire operation may issue a command.
func TestApplyOwnsSessionAcrossHooks(t *testing.T) {
	t.Parallel()
	started, resume := make(chan struct{}), make(chan struct{})
	var observed journal
	h := connector.Hooks{
		Before: func(_ context.Context, op connector.Operation) error {
			if op.Kind == connector.OpApply {
				close(started)
				<-resume
			}
			if op.Kind == connector.OpCommand {
				t.Error("busy Show reached its operation hook")
				return errPolicy
			}
			return nil
		},
		BeforeCommand: func(_ context.Context, _ device.Device, cmd connector.CommandInfo) error {
			observed.add(string(cmd.Op) + ":" + cmd.Text)
			return nil
		},
	}
	script := append(append([]step{}, h3cLogin...),
		reply("system-view\n", "system-view\r\n[core-1]"),
		reply("sysname core-1\n", "sysname core-1\r\n[core-1]"),
		reply("return\n", "return\r\n<core-1>"),
		reply("save force\n", "save force\r\nSaved the current configuration to mainboard device successfully.\r\n<core-1>"),
		connectortest.Hangup("quit\n"))
	opErr, closeErr := hooked(t, script, h).Open(t.Context(), dev("h3c"), func(ctx context.Context, s *connector.Session) error {
		done := make(chan error, 1)
		go func() {
			_, err := s.Apply(ctx, connector.ConfigSet{Lines: change.Commands("sysname core-1"), Save: true})
			done <- err
		}()
		<-started
		_, err := s.Show(ctx, "display clock")
		close(resume)
		if code(err) != failure.CodeBusy {
			t.Errorf("overlapping Show = %v", err)
		}
		return <-done
	})
	if opErr != nil || closeErr != nil {
		t.Fatal(opErr, closeErr)
	}
	want := "login:screen-length disable,apply:system-view,apply:sysname core-1,apply:return,save:save force"
	if got := strings.Join(observed.get(), ","); got != want {
		t.Fatalf("command owners %q, want %q", got, want)
	}
}

// BeforeCommand vetoes one Apply line: the earlier line was sent, the
// vetoed one was not, and Apply still leaves configuration mode.
func TestHookVetoesApplyLine(t *testing.T) {
	t.Parallel()
	var sent []string
	var mu sync.Mutex
	h := connector.Hooks{
		BeforeCommand: func(_ context.Context, _ device.Device, cmd connector.CommandInfo) error {
			if cmd.Op == connector.OpApply && strings.HasPrefix(cmd.Text, "shutdown") {
				return errPolicy
			}
			return nil
		},
		AfterCommand: func(_ context.Context, _ device.Device, ev terminal.Event) {
			mu.Lock()
			defer mu.Unlock()
			sent = append(sent, ev.Command)
		},
	}
	script := append(append([]step{}, h3cLogin...),
		reply("system-view\n", "system-view\r\n[core-1]"),
		reply("interface GigabitEthernet1/0/1\n", "interface GigabitEthernet1/0/1\r\n[core-1-GigabitEthernet1/0/1]"),
		reply("return\n", "return\r\n<core-1>"),
		connectortest.Hangup("quit\n"))
	d := hooked(t, script, h)
	opErr, closeErr := d.Open(t.Context(), dev("h3c"), func(ctx context.Context, s *connector.Session) error {
		rep, err := s.Apply(ctx, connector.ConfigSet{Lines: change.Commands("interface GigabitEthernet1/0/1", "shutdown")})
		if failure.Reason(err) != "vetoed" || len(rep.Lines) != 1 || !s.Healthy() {
			t.Errorf("apply: %+v %v", rep, err)
		}
		return nil
	})
	if opErr != nil || closeErr != nil {
		t.Fatal(opErr, closeErr)
	}
	mu.Lock()
	defer mu.Unlock()
	if strings.Join(sent, ",") != "screen-length disable,system-view,interface GigabitEthernet1/0/1,return" {
		t.Errorf("sent = %v", sent)
	}
}

// OnOpen can refuse a session: the session logs out and Dial fails.
func TestHookOnOpenRefuses(t *testing.T) {
	t.Parallel()
	j := &journal{}
	refuse := connector.Hooks{OnOpen: func(_ context.Context, s *connector.Session) error {
		if s.Host() == "core-1" {
			return errPolicy
		}
		return nil
	}}
	d := hooked(t, append(append([]step{}, h3cLogin...), connectortest.Hangup("quit\n")), j.hooks("audit"), refuse)
	if _, err := d.Dial(t.Context(), dev("h3c")); !errors.Is(err, errPolicy) || failure.Reason(err) != "vetoed" {
		t.Fatalf("dial: %v", err)
	}
	if got := strings.Join(j.get(), ","); !strings.HasSuffix(got, "audit:open,audit:close,audit:after:logout::") {
		t.Errorf("hook calls: %s", got)
	}
}

// A vetoed login never dials.
func TestHookVetoesLogin(t *testing.T) {
	t.Parallel()
	d := hooked(t, nil, connector.Hooks{Before: func(context.Context, connector.Operation) error {
		return failure.New(failure.CodeUnsupported, "maintenance").Because("frozen")
	}})
	if _, err := d.Dial(t.Context(), dev("h3c")); failure.Reason(err) != "frozen" {
		t.Fatalf("dial: %v", err)
	}
}
