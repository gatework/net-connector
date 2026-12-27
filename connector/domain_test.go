package connector_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/gatework/net-connector/connector"
	"github.com/gatework/net-connector/connectortest"
	"github.com/gatework/net-connector/driver"
	"github.com/gatework/net-connector/terminal"
	"github.com/gatework/net-connector/vendors/h3c"
	"github.com/gatework/net-connector/vendors/juniper"
	nboot "github.com/gatework/netops/v2/bootstrap"
	"github.com/gatework/netops/v2/change"
	"github.com/gatework/netops/v2/failure"
)

func TestHookIsolation(t *testing.T) {
	t.Parallel()
	type private struct{}
	path := filepath.Join(t.TempDir(), "deploy.env")
	if err := os.WriteFile(path, []byte("PRIVATE=example\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, err := nboot.WithCredentialFile(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	ctx = context.WithValue(ctx, private{}, "credential")
	check := func(c context.Context) {
		if _, ok := nboot.PinnedCredentials(c); ok || c.Value(private{}) != nil {
			t.Error("caller value visible")
		}
	}
	d := hooked(t, append(slices.Clone(h3cLogin), connectortest.Hangup("quit\n")), func(c context.Context, _ connector.Event) { check(c) }, func(c context.Context, _ connector.Check) error { check(c); return nil })
	op, closeErr := d.Open(ctx, dev("h3c"), func(context.Context, *connector.Session) error { return nil })
	if op != nil || closeErr != nil {
		t.Fatal(op, closeErr)
	}
}

func TestApplyLostSave(t *testing.T) {
	t.Parallel()
	script := append(slices.Clone(h3cLogin), reply("system-view\n", "[core-1]"), reply("vlan 8\n", "[core-1]"), reply("return\n", "<core-1>"), connectortest.Hangup("save force\n"))
	op, _ := dialer(t, script).Open(t.Context(), dev("h3c"), func(ctx context.Context, s *connector.Session) error {
		rep, err := s.Apply(ctx, connector.ConfigSet{Lines: change.Commands("vlan 8"), Save: true})
		if err == nil || rep.Saved || len(rep.Lines) != 1 || !rep.Unanswered() || !rep.NeedsReview() || rep.SaveStage == nil || rep.SaveStage.Status != connector.StageUnanswered || !rep.SaveStage.Sent || rep.SaveStage.Failure != failure.CodeClosed {
			t.Errorf("lost save evidence: %+v err=%v", rep, err)
		}
		return err
	})
	if op == nil {
		t.Fatal("expected disconnect")
	}
}

func TestPolicyReceivesCancellationWithoutCause(t *testing.T) {
	t.Parallel()
	base, stop := context.WithTimeout(t.Context(), time.Minute)
	defer stop()
	ctx, cancel := context.WithCancelCause(connector.WithCorrelationID(base, "batch.1"))
	defer cancel(nil)
	var checked bool
	d := hooked(t, append(slices.Clone(h3cLogin), connectortest.Hangup("quit\n")), nil, func(c context.Context, ch connector.Check) error {
		if ch.Op != connector.OpWrite {
			return nil
		}
		checked = true
		a, ok := c.Deadline()
		b, _ := ctx.Deadline()
		if !ok || !a.Equal(b) || ch.CorrelationID != "batch.1" || ch.SessionID == "" || ch.OperationID == 0 {
			t.Error("lost correlation or deadline")
		}
		cancel(errors.New("private cause"))
		select {
		case <-c.Done():
			if !errors.Is(c.Err(), context.Canceled) || !errors.Is(context.Cause(c), context.Canceled) {
				t.Error("unsafe cancellation cause")
			}
		case <-time.After(time.Second):
			t.Error("missing cancellation")
		}
		return nil
	})
	op, closeErr := d.Open(ctx, dev("h3c"), func(ctx context.Context, s *connector.Session) error {
		return s.Write(ctx, change.Command{Text: "vlan 8"})
	})
	if !checked || !errors.Is(op, context.Canceled) || closeErr != nil {
		t.Fatal(checked, op, closeErr)
	}
}

type mutableSaver struct {
	h3c.Switch
	save  terminal.Procedure
	built int
}

func (v *mutableSaver) SaveProcedure() terminal.Procedure { v.built++; return v.save }

func TestApplyUsesReviewedSnapshot(t *testing.T) {
	t.Parallel()
	v := &mutableSaver{Switch: h3c.New(), save: h3c.New().SaveProcedure()}
	v.save.Steps[0].Sensitive = true
	registry, err := driver.NewRegistry(v)
	if err != nil {
		t.Fatal(err)
	}
	script := append(slices.Clone(h3cLogin), reply("system-view\n", "[core-1]"), reply("vlan 8\n", "[core-1]"), reply("return\n", "<core-1>"), reply("save force\n", "Saved the current configuration to mainboard device successfully.\r\n<core-1>"), connectortest.Hangup("quit\n"))
	o := options(t, connectortest.NewDialer(t, script))
	o.Registry = registry
	var plans, sends int
	o.Policies = []connector.Policy{func(_ context.Context, c connector.Check) error {
		if c.Op == connector.OpSave {
			switch c.Phase {
			case connector.CheckOperation, connector.CheckReady:
				return nil
			case connector.CheckPlan:
				plans++
				v.save.Steps[0].Text = "other"
				v.save.Success[0] = terminal.Sig("other", "^other$")
			case connector.CheckSend:
				sends++
				if c.ParentID == 0 {
					t.Error("missing parent operation")
				}
			}
		}
		return nil
	}}
	d, err := connector.NewDialer(o)
	if err != nil {
		t.Fatal(err)
	}
	op, closeErr := d.Open(t.Context(), dev("h3c"), func(ctx context.Context, s *connector.Session) error {
		rep, err := s.Apply(ctx, connector.ConfigSet{Lines: change.Commands("vlan 8"), Save: true})
		if !rep.Saved || rep.SaveStage == nil || rep.SaveStage.Status != connector.StageConfirmed || rep.NeedsReview() {
			t.Errorf("save %+v: %v", rep.SaveStage, err)
		}
		return err
	})
	if op != nil || closeErr != nil || v.built != 1 || plans != 1 || sends != 1 {
		t.Fatal(op, closeErr, v.built, plans, sends)
	}
}

func TestApplyCheckpointAndRollbackEvidence(t *testing.T) {
	t.Parallel()
	for _, stage := range []connector.OpKind{connector.OpCheckpoint, connector.OpRollback} {
		for _, lost := range []bool{true, false} {
			name := "unconfirmed"
			if lost {
				name = "lost"
			}
			t.Run(string(stage)+"/"+name, func(t *testing.T) {
				t.Parallel()
				script := []step{send("\r\nleaf-1# "), reply("terminal length 0\n", "leaf-1# "), reply("terminal width 511\n", "leaf-1# ")}
				last := "checkpoint plan-7\n"
				if stage == connector.OpRollback {
					script = append(script, reply(last, ".......Done\r\nleaf-1# "), reply("configure terminal\n", "leaf-1(config)# "), reply("nam x\n", "% Invalid command at '^' marker.\r\nleaf-1(config)# "), reply("end\n", "leaf-1# "))
					last = "rollback running-config checkpoint plan-7 atomic\n"
				}
				want := connector.StageUnconfirmed
				if lost {
					want = connector.StageUnanswered
					script = append(script, connectortest.Hangup(last))
				} else {
					script = append(script, reply(last, "leaf-1# "))
					script = append(script, bye(t, "cisco_nxos")...)
				}
				op, _ := dialer(t, script).Open(t.Context(), dev("cisco_nxos"), func(ctx context.Context, s *connector.Session) error {
					rep, err := s.Apply(ctx, connector.ConfigSet{Lines: change.Commands("nam x"), OnError: connector.RollbackOnError, Checkpoint: "plan-7"})
					result := rep.CheckpointStage
					if stage == connector.OpRollback {
						result = rep.RollbackStage
						if rep.CheckpointStage == nil || rep.CheckpointStage.Status != connector.StageConfirmed || rep.Rejected != 1 || failure.Primary(err) != failure.CodeRejected {
							t.Errorf("lost prior outcome %+v: %v", rep, err)
						}
					}
					if result == nil || result.Status != want || !result.Attempted || !result.Sent || !rep.NeedsReview() || rep.Unanswered() != lost || rep.RolledBack {
						t.Errorf("outcome %+v: %v", result, err)
					}
					return err
				})
				if op == nil {
					t.Fatal("expected failure")
				}
			})
		}
	}
}

func TestCandidateKeepsReplyOnWrongMode(t *testing.T) {
	t.Parallel()
	err := open(t, "juniper", junos(configureExclusive, reply(junosLine+"\n", junosOp)), func(ctx context.Context, s *connector.Session) error {
		c, err := s.Candidate(ctx)
		if err != nil {
			return err
		}
		lines, err := c.Load(ctx, change.Commands(junosLine)...)
		if err == nil || len(lines) != 1 || !lines[0].Sent || lines[0].Failure != failure.CodeProtocol {
			t.Errorf("missing reply: %+v %v", lines, err)
		}
		return err
	})
	if failure.Primary(err) != failure.CodeProtocol {
		t.Fatal(err)
	}
}

// The driver advertises conditional confirmation, but the procedure
// only obtains evidence of an ordinary commit.
type ordinaryOnly struct{ revisionDriver }

func (d ordinaryOnly) CommitProcedure(body []string, _ driver.CommitOptions) (terminal.Procedure, error) {
	return d.Junos.CommitProcedure(body, driver.CommitOptions{})
}

func TestCommitRequiresRequestedProof(t *testing.T) {
	t.Parallel()
	script := junos(configureExclusive, reply("run show system commit\n", junosCurrent+junosConfig), reply(junosLine+"\n", junosConfig), commitCheck, reply("commit\n", "commit complete"+junosConfig), exitConfig, connectortest.Hangup("exit\n"))
	o := revisionOptions(t, script)
	reg, err := driver.NewRegistry(ordinaryOnly{revisionDriver{juniper.New()}})
	o.Registry = reg
	if err != nil {
		t.Fatal(err)
	}
	o.Observe = func(_ context.Context, e connector.Event) {
		if e.Kind == connector.OperationFinished && (e.Op == connector.OpCommit || e.Op == connector.OpApply) && e.Confirmed {
			t.Error("reported unproven rollback protection")
		}
	}
	d, err := connector.NewDialer(o)
	if err != nil {
		t.Fatal(err)
	}
	op, closeErr := d.Open(t.Context(), revisionDevice(), func(ctx context.Context, s *connector.Session) error {
		rep, err := s.Apply(ctx, connector.ConfigSet{Lines: change.Commands(junosLine), Commit: driver.CommitOptions{Confirm: 5}})
		if rep.Saved || rep.CommitStage == nil || rep.CommitStage.Status != connector.StageUnconfirmed || !rep.NeedsReview() || rep.Commit == nil || len(rep.Commit.Responses) == 0 {
			t.Errorf("unprotected commit: %+v %v", rep.CommitStage, err)
		}
		return err
	})
	if failure.Primary(op) != failure.CodeUnconfirmed || closeErr != nil {
		t.Fatal(op, closeErr)
	}
}

func TestApplyRejectsUnknownSaveModeBeforeConfiguration(t *testing.T) {
	t.Parallel()
	v := &mutableSaver{Switch: h3c.New(), save: h3c.New().SaveProcedure()}
	v.save.Steps[0].ExpectMode = "unknown"
	reg, err := driver.NewRegistry(v)
	if err != nil {
		t.Fatal(err)
	}
	o := options(t, connectortest.NewDialer(t, append(slices.Clone(h3cLogin), connectortest.Hangup("quit\n"))))
	o.Registry = reg
	d, err := connector.NewDialer(o)
	if err != nil {
		t.Fatal(err)
	}
	op, closeErr := d.Open(t.Context(), dev("h3c"), func(ctx context.Context, s *connector.Session) error {
		set := connector.ConfigSet{Lines: change.Commands("vlan 8"), Save: true}
		if err := s.PreflightApply(ctx, set); failure.Reason(err) != "unknown_mode" {
			t.Fatalf("preflight: %v", err)
		}
		rep, err := s.Apply(ctx, set)
		if len(rep.Lines) != 0 || rep.SaveStage != nil || !s.Healthy() {
			t.Fatal("unexpected effects")
		}
		return err
	})
	if failure.Reason(op) != "unknown_mode" || closeErr != nil {
		t.Fatal(op, closeErr)
	}
}

func TestHookScopeUsesCommandDeadline(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	ctx = connector.WithCorrelationID(connector.WithCorrelationID(ctx, "outer"), "bad\nid")
	outer, _ := ctx.Deadline()
	var observed, checked bool
	d := hooked(t, append(slices.Clone(h3cLogin), reply("display clock\n", "<core-1>"), connectortest.Hangup("quit\n")), func(c context.Context, e connector.Event) {
		if e.Kind == connector.TerminalEvent && e.Op == connector.OpCommand && e.Terminal.Kind == terminal.CommandStart {
			at, ok := c.Deadline()
			observed = ok && at.Before(outer) && e.CorrelationID == "" && e.OperationID != 0
		}
	}, func(c context.Context, ch connector.Check) error {
		if ch.Op == connector.OpCommand && ch.Phase == connector.CheckSend {
			at, ok := c.Deadline()
			checked = ok && at.Before(outer) && ch.CorrelationID == "" && ch.OperationID != 0
		}
		return nil
	})
	op, closeErr := d.Open(ctx, dev("h3c"), func(ctx context.Context, s *connector.Session) error {
		_, err := s.Run(ctx, terminal.Command{Text: "display clock", Timeout: 5 * time.Second})
		return err
	})
	if op != nil || closeErr != nil || !observed || !checked {
		t.Fatal(op, closeErr, observed, checked)
	}
}
