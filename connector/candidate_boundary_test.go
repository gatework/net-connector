package connector_test

import (
	"context"
	"strings"
	"testing"

	"github.com/gatework/net-connector/connector"
	"github.com/gatework/net-connector/connectortest"
	"github.com/gatework/net-connector/driver"
	"github.com/gatework/net-connector/terminal"
	"github.com/gatework/net-connector/vendors/juniper"
	"github.com/gatework/net-connector/vendors/paloalto"
	"github.com/gatework/netops/v2/change"
	"github.com/gatework/netops/v2/failure"
)

func TestCandidateBodyCannotIncludeControlSteps(t *testing.T) {
	t.Parallel()
	for _, platform := range []driver.Committer{juniper.New(), paloalto.New()} {
		for _, line := range []string{"commit", " COMMIT check", "co", "exit configuration-mode", "run show system commit", "configure", "rollback", "load merge", "set x;commit", "set x | save file", "set x\ncommit", "set x\tcommit", "set incomplete \\", "set", "set x \"unterminated", "set x {commit}", "set x 'continued", "set x 'nested \"x\"", "request config-lock remove"} {
			if _, err := platform.CommitProcedure([]string{"set x", line}, driver.CommitOptions{}); err == nil {
				t.Errorf("%T accepted %q", platform, line)
			}
		}
	}
	if _, err := juniper.New().CommitProcedure([]string{junosLine}, driver.CommitOptions{Confirm: 5}); err == nil {
		t.Error("timer-only Junos response cannot identify a pending commit")
	}
}

func TestCandidateEditExamples(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		platform driver.Committer
		lines    []string
	}{
		{paloalto.New(), []string{
			"set deviceconfig system ntp-servers secondary-ntp-server ntp-server-address 198.51.100.12",
			"set address servers ip-netmask 2001:db8::/48",
			"set address servers description \"DMZ operator's servers, group A\"",
			"delete address obsolete",
		}},
		{juniper.New(), []string{
			"set interfaces ge-0/0/0 description \"uplink to core #1\"",
			"set interfaces ge-0/0/0 unit 0 family inet6 address 2001:db8::1/64",
			"activate interfaces ge-0/0/0",
			"deactivate interfaces ge-0/0/1",
		}},
	} {
		if _, err := tc.platform.CommitProcedure(tc.lines, driver.CommitOptions{}); err != nil {
			t.Errorf("%T rejected edits: %v", tc.platform, err)
		}
	}
}

func TestRawCandidateBoundaries(t *testing.T) {
	t.Parallel()
	for _, target := range []string{"juniper", "palo_alto"} {
		start := junosLogin
		if target == "palo_alto" {
			const op = "\r\nadmin@fw(active)> "
			start = []step{send(op), reply("set cli pager off\n", op)}
		}
		err := open(t, target, start, func(ctx context.Context, s *connector.Session) error {
			if err := s.Preflight(ctx, change.Commands("commit"), "", false); code(err) != failure.CodeUnsupported {
				t.Errorf("%s: control in preflight = %v", target, err)
			}
			if err := s.PreflightApply(ctx, connector.ConfigSet{Lines: change.Commands("commit")}); err == nil {
				t.Errorf("%s: control in batch", target)
			}
			if _, err := s.Run(ctx, terminal.Command{Text: "commit check", Sensitive: true}); code(err) != failure.CodeUnsupported {
				t.Fatalf("command: %v", err)
			}
			if err := s.Write(ctx, change.Command{Text: "configure"}); code(err) != failure.CodeUnsupported {
				t.Fatalf("write: %v", err)
			}
			if _, err := s.Run(ctx, terminal.Command{Text: "show clock", Mode: terminal.ModeConfig}); code(err) != failure.CodeUnsupported {
				t.Fatalf("navigation: %v", err)
			}
			if _, err := s.RunScript(ctx, terminal.Script{Name: "candidate", Steps: []terminal.ScriptStep{{Send: "show clock"}, {Send: "commit"}}}); code(err) != failure.CodeUnsupported {
				t.Fatalf("script: %v", err)
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
}

func TestCandidateRejectsKnownControlsBeforeCapture(t *testing.T) {
	t.Parallel()
	err := open(t, "juniper", junos(), func(ctx context.Context, s *connector.Session) error {
		for _, st := range []terminal.ScriptStep{
			{Mode: terminal.ModeConfig},
			{RequireMode: terminal.ModeConfigSub},
			{ExpectMode: terminal.ModeConfig},
			{Allow: terminal.RiskDisruptive},
			{Rules: []terminal.Rule{{Name: "answer", Pattern: "Ready", Reply: terminal.Enter()}}},
		} {
			st.Send = "show {{.topic}}"
			sc := terminal.Script{Name: "query", Steps: []terminal.ScriptStep{
				{Send: "show version", Capture: []terminal.Signature{terminal.Sig("topic", "topic=(?P<topic>.+)")}},
				st,
			}}
			if err := s.PreflightScript(ctx, sc); failure.Reason(err) != "candidate_control" {
				t.Fatalf("preflight missed a known control: %v", err)
			}
			if res, err := s.RunScript(ctx, sc); failure.Reason(err) != "candidate_control" || len(res.Steps) != 0 {
				t.Fatalf("steps=%d, err=%v", len(res.Steps), err)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestCandidateRejectsDynamicControl(t *testing.T) {
	t.Parallel()
	script := junos(reply("show version\n", "operation=commit"+junosOp))
	err := open(t, "juniper", script, func(ctx context.Context, s *connector.Session) error {
		question := terminal.Script{Name: "question", Steps: []terminal.ScriptStep{
			{Send: "show version", Until: []terminal.Signature{terminal.Sig("question", "Confirm")}},
			{Send: "commit"},
		}}
		if err := s.PreflightScript(ctx, question); failure.Reason(err) != "candidate_control" {
			t.Fatalf("protocol continuation preflight: %v", err)
		}
		if _, err := s.RunScript(ctx, question); failure.Reason(err) != "candidate_control" {
			t.Fatalf("protocol continuation: %v", err)
		}
		res, err := s.RunScript(ctx, terminal.Script{Name: "dynamic", Steps: []terminal.ScriptStep{
			{Send: "show version", Capture: []terminal.Signature{terminal.Sig("operation", "operation=(?P<operation>commit)")}},
			{Send: "{{.operation}}", Sensitive: true},
		}})
		if failure.Reason(err) != "candidate_control" || len(res.Steps) < 1 || !res.Steps[0].OK() {
			t.Fatalf("expanded control: %v, %v", res, err)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestSharedCandidateRequiresExplicitCommit(t *testing.T) {
	t.Parallel()
	const op = "\r\nadmin@fw(active)> "
	const conf = "\r\n[edit]\r\nadmin@fw(active)# "
	const edit = "set deviceconfig system hostname fw"
	const token = "baseline-private"
	script := []step{
		send(op), reply("set cli pager off\n", op),
		reply("request config-lock add comment "+token+"\n", op),
		reply("request commit-lock add comment "+token+"\n", op),
		reply("configure\n", conf), reply(edit+"\n", conf),
		reply("commit\n", "Configuration committed successfully"+conf), reply("exit\n", op),
		reply("request commit-lock remove admin admin\n", op),
		reply("request config-lock remove\n", op), connectortest.Hangup("exit\n"),
	}
	var lockOps, sends int
	d := hooked(t, script, nil, func(_ context.Context, c connector.Check) error {
		if c.Op == connector.OpSharedLock && c.Phase == connector.CheckOperation {
			lockOps++
		}
		if c.Op == connector.OpSharedLock && (c.Phase == connector.CheckPlan || c.Phase == connector.CheckSend) {
			if c.Step != 1 || c.Save {
				t.Errorf("shared lock %s: step=%d save=%t", c.Phase, c.Step, c.Save)
			}
			if !c.Sensitive || strings.Contains(c.Text, token) || strings.Contains(c.Text, "admin") {
				t.Errorf("leaked lock command to policy")
			}
			if c.Phase == connector.CheckSend {
				sends++
			}
		}
		return nil
	})
	opErr, closeErr := d.Open(t.Context(), dev("palo_alto"), func(ctx context.Context, s *connector.Session) error {
		lines := change.Commands(edit)
		set := connector.ConfigSet{Lines: lines}
		if _, err := s.Commit(ctx, []string{edit}, driver.CommitOptions{}); failure.Reason(err) != "candidate_isolation" {
			t.Fatalf("commit: %v", err)
		}
		if err := s.PreflightApply(ctx, set); failure.Reason(err) != "candidate_isolation" {
			t.Fatalf("preflight: %v", err)
		}
		if _, err := s.Apply(ctx, set); failure.Reason(err) != "candidate_isolation" {
			t.Fatalf("apply: %v", err)
		}
		if _, err := s.CommitShared(ctx, change.Commands(edit, "commit")); failure.Reason(err) != "candidate_edit" {
			t.Fatalf("control: %v", err)
		}
		if err := s.PreflightSharedCommit(ctx, lines); err != nil {
			return err
		}
		bad := driver.SharedLock{Action: driver.ReleaseCommitLock, Admin: "admin\ncommit"}
		if err := s.LockShared(ctx, bad); code(err) != failure.CodeInvalid {
			t.Fatalf("bad lock: %v", err)
		}
		actions := []driver.SharedLock{
			{Action: driver.AcquireConfigLock, Token: token},
			{Action: driver.AcquireCommitLock, Token: token},
			{Action: driver.ReleaseCommitLock, Admin: "admin"},
			{Action: driver.ReleaseConfigLock},
		}
		if err := s.PreflightSharedLocks(ctx, actions); err != nil {
			return err
		}
		for i, a := range actions {
			if i == 2 {
				rec, err := s.CommitShared(ctx, lines)
				if err != nil {
					return err
				}
				if rec.Evidence != "commit_ok" {
					t.Fatalf("missing receipt: %+v", rec)
				}
			}
			if err := s.LockShared(ctx, a); err != nil {
				return err
			}
		}
		return nil
	})
	if opErr != nil || closeErr != nil || lockOps != 8 || sends != 4 {
		t.Fatalf("commit: %v, close: %v, lock operations: %d, sends: %d", opErr, closeErr, lockOps, sends)
	}
}

func TestPartialCandidateVetoRequiresDiscard(t *testing.T) {
	t.Parallel()
	script := junos(configureExclusive, reply(junosLine+"\n", junosConfig), exitConfig, connectortest.Hangup("exit\n"))
	d := hooked(t, script, nil, func(_ context.Context, c connector.Check) error {
		if c.Op == connector.OpCandidateLoad && c.Phase == connector.CheckSend && c.Step == 2 {
			return errPolicy
		}
		return nil
	})
	op, closeErr := d.Open(t.Context(), dev("juniper"), func(ctx context.Context, s *connector.Session) error {
		c, err := s.Candidate(ctx)
		if err != nil {
			return err
		}
		lines, err := c.Load(ctx, change.Commands(junosLine, "set system services ssh")...)
		if err == nil || len(lines) != 1 || !lines[0].Sent {
			t.Fatalf("partial veto: %+v %v", lines, err)
		}
		if _, err := c.Commit(ctx, driver.CommitOptions{}); failure.Reason(err) != "candidate_discard_only" {
			t.Fatalf("commit after partial veto = %v", err)
		}
		return c.Discard(ctx)
	})
	if op != nil || closeErr != nil {
		t.Fatal(op, closeErr)
	}
}
