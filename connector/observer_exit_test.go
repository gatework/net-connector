package connector_test

import (
	"context"
	"runtime"
	"slices"
	"testing"
	"time"

	"github.com/gatework/net-connector/connector"
	"github.com/gatework/net-connector/connectortest"
	"github.com/gatework/net-connector/terminal"
	"github.com/gatework/net-connector/transport"
	"github.com/gatework/netops/v2/failure"
)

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
