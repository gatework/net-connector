package connector_test

import (
	"context"
	"runtime"
	"slices"
	"sync"
	"testing"

	"github.com/gatework/net-connector/connector"
	"github.com/gatework/net-connector/connectortest"
	"github.com/gatework/net-connector/driver"
	"github.com/gatework/net-connector/terminal"
	"github.com/gatework/netops/v2/change"
	"github.com/gatework/netops/v2/failure"
)

func interruptedCall(t *testing.T, call func() error) {
	t.Helper()
	var wg sync.WaitGroup
	wg.Go(func() {
		err := call()
		t.Errorf("expected callback to exit the goroutine, got %v", err)
	})
	wg.Wait()
}

func TestCandidateLoadInterrupted(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		step int
	}{
		{"before first send", 1},
		{"after first send", 2},
		{"completion observer", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			script := junos(configureExclusive, reply(junosLine+"\n", junosConfig), exitConfig, connectortest.Hangup("exit\n"))
			var observer connector.Observer
			exited := false
			if tc.step == 0 {
				observer = func(_ context.Context, e connector.Event) {
					if !exited && e.Op == connector.OpCandidateLoad && e.Kind == connector.OperationFinished {
						exited = true
						runtime.Goexit()
					}
				}
			}
			d := hooked(t, script, observer, func(_ context.Context, c connector.Check) error {
				if !exited && c.Op == connector.OpCandidateLoad && c.Phase == connector.CheckSend && c.Step == tc.step {
					exited = true
					runtime.Goexit()
				}
				return nil
			})
			ctx := t.Context()
			s, err := d.Dial(ctx, dev("juniper"))
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			c, err := s.Candidate(ctx)
			if err != nil {
				t.Fatal(err)
			}
			lines := change.Commands(junosLine)
			if tc.step == 2 {
				lines = append(lines, change.Command{Text: "set system services ssh"})
			}
			interruptedCall(t, func() error {
				_, err := c.Load(ctx, lines...)
				return err
			})
			if !exited || !s.Healthy() {
				t.Fatalf("exit=%v, healthy=%v", exited, s.Healthy())
			}
			if tc.step == 1 {
				if got, err := c.Load(ctx, lines...); err != nil || len(got) != 1 || !got[0].Sent {
					t.Fatalf("retry after zero writes: %+v, %v", got, err)
				}
			} else {
				if _, err := c.Commit(ctx, driver.CommitOptions{}); failure.Reason(err) != "candidate_discard_only" {
					t.Fatalf("commit after interruption: %v", err)
				}
				if _, err := c.Load(ctx, lines...); failure.Reason(err) != "candidate_discard_only" {
					t.Fatalf("load after interruption: %v", err)
				}
			}
			if err := c.Discard(ctx); err != nil {
				t.Fatalf("discard: %v", err)
			}
		})
	}
}

func TestCandidateCommitInterrupted(t *testing.T) {
	t.Parallel()
	for _, method := range []string{"candidate", "commit", "apply", "shared"} {
		t.Run(method, func(t *testing.T) {
			t.Parallel()
			platform, exit, edit := "juniper", "exit configuration-mode", junosLine
			load := reply(edit+"\n", junosConfig)
			guard := reply("run show system commit\n", junosCurrent+junosConfig)
			script := junos(configureExclusive, guard, load)
			if method == "candidate" {
				script = junos(configureExclusive, load, guard)
			}
			script = append(script, commitCheck, reply("commit\n", "commit complete"+junosConfig))
			if method == "shared" {
				platform, exit, edit = "palo_alto", "exit", "set deviceconfig system hostname fw"
				const op = "\r\nadmin@fw(active)> "
				const cfg = "\r\n[edit]\r\nadmin@fw(active)# "
				script = []step{send(op), reply("set cli pager off\n", op), reply("configure\n", cfg),
					reply(edit+"\n", cfg), reply("commit\n", "Configuration committed successfully"+cfg)}
			}
			// There must be no cleanup or replay after the commit was sent.
			d := hooked(t, script, nil, func(_ context.Context, c connector.Check) error {
				if c.Phase == connector.CheckSend && c.Text == exit {
					runtime.Goexit()
				}
				return nil
			})
			ctx := t.Context()
			s, err := d.Dial(ctx, dev(platform))
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			lines := change.Commands(edit)
			var candidate *connector.Candidate
			if method == "candidate" {
				candidate, err = s.Candidate(ctx)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := candidate.Load(ctx, lines...); err != nil {
					t.Fatal(err)
				}
			}
			interruptedCall(t, func() error {
				switch method {
				case "candidate":
					_, err := candidate.Commit(ctx, driver.CommitOptions{})
					return err
				case "apply":
					_, err := s.Apply(ctx, connector.ConfigSet{Lines: lines})
					return err
				case "shared":
					_, err := s.CommitShared(ctx, lines)
					return err
				default:
					_, err := s.Commit(ctx, []string{edit}, driver.CommitOptions{})
					return err
				}
			})
			if s.Healthy() {
				t.Fatal("interrupted commit left a reusable session")
			}
			if candidate != nil {
				if _, err := candidate.Commit(ctx, driver.CommitOptions{}); code(err) != failure.CodeClosed {
					t.Fatalf("reused interrupted candidate: %v", err)
				}
			}
			if _, err := s.Show(ctx, "show version"); code(err) != failure.CodeClosed {
				t.Fatalf("reused interrupted session: %v", err)
			}
		})
	}
}

func TestCandidateOpenInterruptedAtHandoff(t *testing.T) {
	t.Parallel()
	d := hooked(t, junos(configureExclusive), func(_ context.Context, e connector.Event) {
		if e.Op == connector.OpCandidateOpen && e.Kind == connector.OperationFinished {
			runtime.Goexit()
		}
	})
	s, err := d.Dial(t.Context(), dev("juniper"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	interruptedCall(t, func() error {
		_, err := s.Candidate(t.Context())
		return err
	})
	if s.Healthy() {
		t.Fatal("orphaned candidate after interrupted handoff")
	}
}

func TestCandidateApplyInterruptedAtHandoff(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		reply string
		want  failure.Code
	}{
		{"before first send", "", failure.CodeInvalid},
		{"after commit", "commit complete" + junosConfig, failure.CodeUnset},
		{"unconfirmed commit", junosConfig, failure.CodeUnconfirmed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			sent := tc.reply != ""
			script := junos(connectortest.Hangup("exit\n"))
			if sent {
				script = junos(configureExclusive, reply("run show system commit\n", junosCurrent+junosConfig),
					reply(junosLine+"\n", junosConfig), commitCheck, reply("commit\n", tc.reply), exitConfig)
			}
			var apply, commit connector.Event
			d := hooked(t, script, func(_ context.Context, e connector.Event) {
				if e.Kind != connector.OperationFinished {
					return
				}
				if e.Op == connector.OpCommit {
					commit = e
				}
				if e.Op == connector.OpApply {
					apply = e
					runtime.Goexit()
				}
			}, func(_ context.Context, c connector.Check) error {
				if !sent && c.Phase == connector.CheckSend {
					return errPolicy
				}
				return nil
			})
			ctx := t.Context()
			s, err := d.Dial(ctx, dev("juniper"))
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			interruptedCall(t, func() error {
				_, err := s.Apply(ctx, connector.ConfigSet{Lines: change.Commands(junosLine)})
				return err
			})
			if apply.OperationID == 0 || apply.OperationID != commit.ParentID || apply.Code != tc.want ||
				apply.Confirmed != (tc.want == failure.CodeUnset) || apply.Accepted+apply.Rejected+apply.Unanswered != 0 ||
				(commit.Accepted > 0) != sent {
				t.Fatalf("apply=%+v, commit=%+v", apply, commit)
			}
			if s.Healthy() == sent {
				t.Fatalf("sent=%v, healthy=%v", sent, s.Healthy())
			}
			if sent {
				if _, err := s.Show(ctx, "show version"); code(err) != failure.CodeClosed {
					t.Fatalf("reused interrupted apply: %v", err)
				}
			}
		})
	}
}

func TestCandidateInterruptedOnFirstPrompt(t *testing.T) {
	t.Parallel()
	for _, kind := range []connector.EventKind{connector.RoleChanged, connector.TerminalEvent} {
		t.Run(string(kind), func(t *testing.T) {
			t.Parallel()
			const op = "\r\nadmin@fw(active)> "
			const cfg = "\r\n[edit]\r\nadmin@fw(active-secondary)# "
			script := []step{send(op), reply("set cli pager off\n", op), reply("configure\n", cfg)}
			var command terminal.Event
			var result connector.Event
			d := hooked(t, script, func(_ context.Context, e connector.Event) {
				if e.Op != connector.OpCommit {
					return
				}
				if e.Kind == kind && (kind == connector.RoleChanged || e.Terminal.Kind == terminal.ModeChanged) {
					runtime.Goexit()
				}
				if e.Terminal.Kind == terminal.CommandDone {
					command = e.Terminal
				}
				if e.Kind == connector.OperationFinished {
					result = e
				}
			})
			ctx := t.Context()
			s, err := d.Dial(ctx, dev("palo_alto"))
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			interruptedCall(t, func() error {
				_, err := s.CommitShared(ctx, change.Commands("set deviceconfig system hostname fw"))
				return err
			})
			if s.Healthy() || !command.Attempted || !command.Sent || command.Written != len("configure\n") ||
				command.Verdict != terminal.Unanswered || command.Failure != failure.CodeInternal ||
				result.Code != failure.CodeInternal || result.Unanswered != 1 {
				t.Fatalf("healthy=%v, command=%+v, commit=%+v", s.Healthy(), command, result)
			}
			if _, err := s.Show(ctx, "show system info"); code(err) != failure.CodeClosed {
				t.Fatalf("reused interrupted shared commit: %v", err)
			}
		})
	}
}

func TestCandidateRejectedOutsideConfiguration(t *testing.T) {
	t.Parallel()
	script := junos(configureExclusive, reply(junosLine+"\n", "syntax error."+junosOp), reply("show version\n", "Junos"+junosOp))
	err := open(t, "juniper", script, func(ctx context.Context, s *connector.Session) error {
		c, err := s.Candidate(ctx)
		if err != nil {
			return err
		}
		lines, err := c.Load(ctx, change.Commands(junosLine, "set system services ssh")...)
		if !slices.Equal(failure.Classify(err), []failure.Code{failure.CodeRejected, failure.CodeProtocol}) ||
			failure.Reason(err) != string(terminal.ReasonInvalidInput) {
			t.Errorf("rejection plus mode change: %v", err)
		}
		if len(lines) != 1 || !lines[0].Sent || lines[0].Verdict != terminal.Rejected ||
			lines[0].Reason != terminal.ReasonInvalidInput || lines[0].Failure != failure.CodeProtocol {
			t.Errorf("lost line evidence: %+v", lines)
		}
		if _, err := c.Commit(ctx, driver.CommitOptions{}); failure.Reason(err) != "candidate_closed" {
			t.Errorf("reused invalid candidate: %v", err)
		}
		_, err = s.Show(ctx, "show version")
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
}
