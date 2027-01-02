package connector_test

import (
	"context"
	"errors"
	"runtime"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gatework/net-connector/connector"
	"github.com/gatework/net-connector/connectortest"
	"github.com/gatework/net-connector/terminal"
	"github.com/gatework/net-connector/transport"
	"github.com/gatework/netops/v2/change"
	"github.com/gatework/netops/v2/failure"
)

func TestRecoveryObserverExitKeepsInitialWrite(t *testing.T) {
	t.Parallel()
	for _, when := range []string{"abort", "role", "resync"} {
		t.Run(when, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				const active = "\r\nadmin@fw(active)> "
				const query = "show system info"
				script := []step{send(active), reply("set cli pager off\n", active), reply(query+"\n", "")}
				if when != "abort" {
					script = append(script, reply("\x03", "\r\nadmin@fw(passive)> "+active))
				}
				var done terminal.Event
				d := hooked(t, script, func(_ context.Context, ev connector.Event) {
					if ev.Op != connector.OpCommand {
						return
					}
					if when == "abort" && ev.Terminal.Kind == terminal.Abort ||
						when == "role" && ev.Kind == connector.RoleChanged ||
						when == "resync" && ev.Terminal.Kind == terminal.Resync {
						runtime.Goexit()
					}
					if ev.Terminal.Kind == terminal.CommandDone {
						done = ev.Terminal
					}
				})
				s, err := d.Dial(t.Context(), dev("palo_alto"))
				if err != nil {
					t.Fatal(err)
				}
				defer s.Close()
				interruptedCall(t, func() error {
					_, err := s.Run(t.Context(), terminal.Command{Text: query, Idle: time.Second})
					return err
				})
				if s.Healthy() || !done.Sent || done.Written != len(query+"\n") || done.Verdict != terminal.Unanswered || done.Failure != failure.CodeInternal {
					t.Errorf("healthy=%t, done=%+v", s.Healthy(), done)
				}
			})
		})
	}
}

func TestSlotReleasedExitRetainsCloseErrors(t *testing.T) {
	t.Parallel()
	script := append(slices.Clone(h3cLogin), connectortest.Hangup("quit\n"))
	transportErr, sinkErr := errors.New("transport fault"), errors.New("recording fault")
	o := options(t, closeFaultDialer{connectortest.NewDialer(t, script, script), transportErr})
	o.PerDevice = 1
	o.Recorder = func(string) (terminal.Recording, error) { return closeFaultSink{sinkErr}, nil }
	releases := 0
	o.Observe = func(_ context.Context, ev connector.Event) {
		if ev.Kind == connector.SlotReleased {
			releases++
			if releases == 1 {
				runtime.Goexit()
			}
		}
	}
	d, err := connector.NewDialer(o)
	if err != nil {
		t.Fatal(err)
	}
	s, err := d.Dial(t.Context(), dev("h3c"))
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	wg.Go(func() {
		err := s.Close()
		t.Errorf("release observer returned: %v", err)
	})
	wg.Wait()
	for range 2 {
		if err := s.Close(); !errors.Is(err, transportErr) || !errors.Is(err, sinkErr) || code(err) != failure.CodeClosed {
			t.Errorf("lost close errors: %v", err)
		}
	}
	if releases != 1 {
		t.Fatalf("released %d times", releases)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	next, err := d.Dial(ctx, dev("h3c"))
	if err != nil {
		t.Fatalf("slot retained: %v", err)
	}
	if err := next.Close(); !errors.Is(err, transportErr) || !errors.Is(err, sinkErr) || releases != 2 {
		t.Fatalf("next close: %v, releases=%d", err, releases)
	}
}

func TestPolicyExitInterruptsOperation(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		op    connector.OpKind
		phase connector.Phase
		want  []connector.OpKind
		run   func(context.Context, *connector.Session) error
	}{
		{
			connector.OpCommand, connector.CheckSend, []connector.OpKind{connector.OpCommand},
			func(ctx context.Context, s *connector.Session) error {
				_, err := s.Show(ctx, "display version")
				return err
			},
		},
		{
			connector.OpConfig, connector.CheckOperation, []connector.OpKind{connector.OpConfig, connector.OpBackup},
			func(ctx context.Context, s *connector.Session) error {
				_, err := s.Backup(ctx, connector.BackupOptions{Via: connector.ViaSession})
				return err
			},
		},
		{
			connector.OpSave, connector.CheckPlan, []connector.OpKind{connector.OpPreflight},
			func(ctx context.Context, s *connector.Session) error {
				return s.PreflightApply(ctx, connector.ConfigSet{Lines: change.Commands("sysname core-1"), Save: true})
			},
		},
	} {
		t.Run(string(tc.op), func(t *testing.T) {
			t.Parallel()
			script := append(slices.Clone(h3cLogin), reply("display clock\n", "10:00\r\n<core-1>"), connectortest.Hangup("quit\n"))
			var interrupted connector.Check
			var finished []connector.Event
			observe := func(_ context.Context, e connector.Event) {
				if e.Kind == connector.OperationFinished && e.Op != connector.OpLogin {
					finished = append(finished, e)
				}
			}
			policy := func(_ context.Context, c connector.Check) error {
				if c.Op == tc.op && c.Phase == tc.phase && interrupted.OperationID == 0 {
					interrupted = c
					runtime.Goexit()
				}
				return nil
			}
			s, err := hooked(t, script, observe, policy).Dial(t.Context(), dev("h3c"))
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			var wg sync.WaitGroup
			wg.Go(func() {
				err := tc.run(t.Context(), s)
				t.Errorf("policy returned: %v", err)
			})
			wg.Wait()
			if len(finished) != len(tc.want) || interrupted.OperationID != finished[0].OperationID || interrupted.ParentID != finished[0].ParentID {
				t.Fatalf("check=%+v, completions=%+v", interrupted, finished)
			}
			for i, op := range tc.want {
				ev := finished[i]
				var parent uint64
				if i+1 < len(finished) {
					parent = finished[i+1].OperationID
				}
				if ev.Op != op || ev.ParentID != parent || ev.Code != failure.CodeInternal {
					t.Errorf("interrupted %s: %+v", op, ev)
				}
			}
			if text, err := s.Show(t.Context(), "display clock"); err != nil || text != "10:00" || finished[len(finished)-1].Code != failure.CodeUnset {
				t.Fatalf("next operation: %q, %v", text, err)
			}
		})
	}
}

func TestObserverExitDuringDialogue(t *testing.T) {
	t.Parallel()
	for _, kind := range []terminal.EventKind{terminal.Page, terminal.ReplySent, terminal.Question} {
		t.Run(string(kind), func(t *testing.T) {
			t.Parallel()
			const line = "display clock"
			cmd := terminal.Command{Text: line}
			first := slices.Clone(h3cLogin)
			if kind == terminal.Page {
				first = append(first, reply(line+"\n", "10:00\r\n--More--"))
			} else {
				first = append(first, reply(line+"\n", "Proceed"))
				if kind == terminal.ReplySent {
					cmd.Rules = []terminal.Rule{{Name: "continue", Pattern: "Proceed", Reply: terminal.Enter()}}
					first = append(first, reply("\n", ""))
				}
			}
			// The first peer rejects any extra bytes, including logout.
			second := append(slices.Clone(h3cLogin), connectortest.Hangup("quit\n"))
			o := options(t, connectortest.NewDialer(t, first, second))
			o.PerDevice = 1
			var command terminal.Event
			var outcome connector.Event
			o.Observe = func(_ context.Context, event connector.Event) {
				if event.Op != connector.OpCommand && event.Op != connector.OpScript {
					return
				}
				switch {
				case event.Terminal.Kind == kind:
					runtime.Goexit()
				case event.Terminal.Kind == terminal.CommandDone:
					command = event.Terminal
				case event.Kind == connector.OperationFinished:
					outcome = event
				}
			}
			d, err := connector.NewDialer(o)
			if err != nil {
				t.Fatal(err)
			}
			s, err := d.Dial(t.Context(), dev("h3c"))
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			done := make(chan struct{})
			go func() {
				defer close(done)
				var err error
				if kind == terminal.Question {
					_, err = s.RunScript(t.Context(), terminal.Script{Name: "dialogue", Steps: []terminal.ScriptStep{
						{Send: line, Until: []terminal.Signature{terminal.Sig("prompt", "Proceed")}}, {Send: "yes"},
					}})
				} else {
					_, err = s.Run(t.Context(), cmd)
				}
				t.Errorf("dialogue returned: %v", err)
			}()
			<-done
			if s.Healthy() || !command.Attempted || !command.Sent || command.Verdict != terminal.Unanswered ||
				command.Failure != failure.CodeInternal || outcome.Unanswered != 1 || outcome.Code != failure.CodeInternal {
				t.Fatalf("interrupted dialogue: %+v, %+v", command, outcome)
			}
			if _, err := s.Show(t.Context(), line); code(err) != failure.CodeClosed {
				t.Fatalf("reused interrupted session: %v", err)
			}
			if err := s.Close(); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			next, err := d.Dial(ctx, dev("h3c"))
			if err != nil {
				t.Fatal(err)
			}
			if err := next.Close(); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// Goexit unwinds defers without returning to the caller. Ownership must
// not be lost when an observer exits at either end of an operation.
func TestObserverExitReleasesSession(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		op   connector.OpKind
		kind connector.EventKind
	}{
		{connector.OpLogin, connector.TransportEvent},
		{connector.OpLogin, connector.OperationFinished},
		{connector.OpCommand, connector.OperationStarted},
		{connector.OpCommand, connector.OperationFinished},
		{connector.OpLogout, connector.OperationStarted},
	} {
		t.Run(string(tc.op)+"/"+string(tc.kind), func(t *testing.T) {
			t.Parallel()
			first := slices.Clone(h3cLogin)
			if tc.op == connector.OpCommand && tc.kind == connector.OperationFinished {
				first = append(first, reply("display clock\n", "10:00\r\n<core-1>"))
			}
			if tc.kind == connector.TransportEvent {
				first = nil
			} else if tc.op != connector.OpLogout {
				first = append(first, connectortest.Hangup("quit\n"))
			}
			second := append(slices.Clone(h3cLogin), connectortest.Hangup("quit\n"))
			o := options(t, connectortest.NewDialer(t, first, second))
			o.PerDevice = 1
			var exited bool
			o.Observe = func(_ context.Context, event connector.Event) {
				if tc.kind == connector.TransportEvent && event.Transport.Kind != transport.EventConnected {
					return
				}
				if !exited && event.Op == tc.op && event.Kind == tc.kind {
					exited = true
					runtime.Goexit()
				}
			}
			d, err := connector.NewDialer(o)
			if err != nil {
				t.Fatal(err)
			}
			finished := make(chan struct{})
			go func() {
				defer close(finished)
				op, closed := d.Open(t.Context(), dev("h3c"), func(ctx context.Context, s *connector.Session) error {
					if tc.op == connector.OpCommand {
						_, err := s.Show(ctx, "display clock")
						return err
					}
					return nil
				})
				t.Errorf("observer returned: operation=%v close=%v", op, closed)
			}()
			<-finished
			if !exited {
				t.Fatal("observer never ran")
			}
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
			defer cancel()
			s, err := d.Dial(ctx, dev("h3c"))
			if err != nil {
				t.Fatalf("slot retained after observer exit: %v", err)
			}
			if err := s.Close(); err != nil {
				t.Fatal(err)
			}
		})
	}
}
