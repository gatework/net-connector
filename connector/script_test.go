package connector_test

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/gatework/expect"
	"github.com/gatework/net-connector/connector"
	"github.com/gatework/net-connector/script"
	"github.com/gatework/net-connector/terminal"
	"github.com/gatework/netops/v2/budget"
	"github.com/gatework/netops/v2/failure"
	"github.com/gatework/netops/v2/secret"
)

func TestRunScript(t *testing.T) {
	t.Parallel()
	sc, err := script.Load("../script/testdata/rotate-ntp.yaml")
	if err != nil {
		t.Fatal(err)
	}
	script := append(slices.Clone(h3cLogin),
		reply("display ntp-service sessions\n", "display ntp-service sessions\r\n  [1] 198.51.100.7    Reference:INIT  Stratum:16\r\n Total sessions: 1\r\n<core-1>"),
		reply("system-view\n", "system-view\r\n[core-1]"),
		reply("undo ntp-service unicast-server 198.51.100.7\n", "undo ntp-service unicast-server 198.51.100.7\r\n[core-1]"),
		reply("ntp-service unicast-server 192.0.2.1\n", "ntp-service unicast-server 192.0.2.1\r\n[core-1]"),
		reply("return\n", "return\r\n<core-1>"),
		reply("save force\n", "save force\r\nSaved the current configuration to mainboard device successfully.\r\n<core-1>"),
	)
	err = open(t, "h3c", script, func(ctx context.Context, s *connector.Session) error {
		if err := s.PreflightScript(ctx, sc); err != nil {
			return err
		}
		res, err := s.RunScript(ctx, sc)
		if err == nil && (res.Vars["old"] != "198.51.100.7" || len(res.Steps) != 4 || res.Steps[3].Evidence != "expected") {
			t.Errorf("result = %+v", res)
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestRunScriptStopsOnConfigurationExit(t *testing.T) {
	t.Parallel()
	sc, err := script.Load("../script/testdata/rotate-ntp.yaml")
	if err != nil {
		t.Fatal(err)
	}
	sc.Steps[1].Continue = true
	dialogue := append(slices.Clone(h3cLogin),
		reply("display ntp-service sessions\n", "  [1] 198.51.100.7    Reference:INIT\r\n<core-1>"),
		reply("system-view\n", "[core-1]"),
		reply("undo ntp-service unicast-server 198.51.100.7\n", "<core-1>"),
		reply("display clock\n", "UTC\r\n<core-1>"),
	)
	err = open(t, "h3c", dialogue, func(ctx context.Context, s *connector.Session) error {
		res, err := s.RunScript(ctx, sc)
		if code(err) != failure.CodeProtocol || failure.Reason(err) != "unexpected_mode" ||
			len(res.Steps) != 2 || res.Failed != 1 || !res.Steps[1].Response.Sent || res.Steps[1].Response.Mode != terminal.ModeUser {
			t.Fatalf("steps=%d failed=%d err=%v", len(res.Steps), res.Failed, err)
		}
		// Neither automatic re-entry nor the final save may reach the device.
		if got, err := s.Show(ctx, "display clock"); err != nil || got != "UTC" {
			t.Fatalf("subsequent read = %q, %v", got, err)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestPreflightScriptReviewsOnlyKnownCommands(t *testing.T) {
	t.Parallel()
	sc := terminal.Script{Name: "review", Steps: []terminal.ScriptStep{
		{Send: "display clock", Capture: []terminal.Signature{terminal.Sig("zone", "zone=(?P<zone>[A-Z]+)")}},
		{Send: "display {{.zone}}"},
		{Send: "private command", RequireMode: terminal.ModeUser, Sensitive: true},
		{Send: "copy", Until: []terminal.Signature{terminal.Sig("path", "Path:")}},
		{Send: "private answer", ExpectMode: terminal.ModeUser},
	}}
	var steps []int
	var preflights, executions, operations int
	var veto connector.Phase
	policy := func(_ context.Context, c connector.Check) error {
		if c.Op != connector.OpScript {
			return nil
		}
		if !c.Write || c.Save || strings.Contains(c.Text, "private") {
			t.Error("wrong script intent or sensitive data in policy")
		}
		switch c.Phase {
		case connector.CheckOperation:
			operations++
			if veto == connector.CheckOperation {
				return errPolicy
			}
		case connector.CheckPlan:
			steps = append(steps, c.Step)
			if c.Step == 3 && (!c.Sensitive || c.Text != secret.Mask || c.Mode != terminal.ModeUser) {
				t.Error("sensitive command lost its mask or required mode")
			}
			if veto == connector.CheckPlan && c.Step == 3 {
				return errPolicy
			}
		case connector.CheckReady, connector.CheckSend:
			t.Errorf("unexpected phase %s", c.Phase)
		}
		return nil
	}
	observe := func(_ context.Context, e connector.Event) {
		if e.Kind == connector.OperationStarted {
			if e.Op == connector.OpPreflight {
				preflights++
			}
			if e.Op == connector.OpScript {
				executions++
			}
		}
	}
	d := hooked(t, slices.Concat(h3cLogin, bye(t, "h3c")), observe, policy)
	op, closed := d.Open(t.Context(), dev("h3c"), func(ctx context.Context, s *connector.Session) error {
		if err := s.PreflightScript(ctx, sc); err != nil {
			return err
		}
		if preflights != 1 || executions != 0 || operations != 1 || !slices.Equal(steps, []int{1, 3, 4}) {
			t.Fatalf("preflights=%d executions=%d reviews=%d steps=%v", preflights, executions, operations, steps)
		}
		veto = connector.CheckOperation
		if err := s.PreflightScript(ctx, sc); !errors.Is(err, errPolicy) || operations != 2 || len(steps) != 3 || !s.Healthy() {
			t.Fatalf("operation veto reached the plan: %v, reviews=%d steps=%v", err, operations, steps)
		}
		veto = connector.CheckPlan
		if err := s.PreflightScript(ctx, sc); !errors.Is(err, errPolicy) {
			t.Fatalf("preflight did not honor veto: %v", err)
		}
		res, err := s.RunScript(ctx, sc)
		if !errors.Is(err, errPolicy) || len(res.Steps) != 0 || !s.Healthy() || executions != 1 ||
			operations != 4 || !slices.Equal(steps, []int{1, 3, 4, 1, 3, 1, 3}) {
			t.Fatalf("execution=%v, reviews=%d steps=%v", err, operations, steps)
		}
		return nil
	})
	if op != nil || closed != nil {
		t.Fatal(op, closed)
	}
}

func TestRunScriptRefusedOnStandby(t *testing.T) {
	t.Parallel()
	sc, _ := script.Parse([]byte("name: x\nsteps: [{send: save all}]"))
	ro, _ := script.Parse([]byte("name: y\nsteps: [{send: show version, expect: ['SG-6000']}]"))
	steps := []step{
		send("\r\nSG-6000(B)# "),
		reply("terminal length 0\n", "terminal length 0\r\nSG-6000(B)# "),
		reply("show version\n", "show version\r\nHillstone Networks StoneOS software, SG-6000\r\nSG-6000(B)# "),
	}
	err := open(t, "hillstone", steps, func(ctx context.Context, s *connector.Session) error {
		if _, err := s.RunScript(ctx, sc); code(err) != failure.CodeUnsupported {
			t.Errorf("write script on backup: %v", err)
		}
		for _, st := range []terminal.ScriptStep{
			{Send: "show clock", RequireMode: terminal.ModeConfigSub},
			{Send: "show clock", ExpectMode: terminal.ModeConfig},
			{Send: "show clock", Rules: []terminal.Rule{{Name: "continue", Pattern: "Continue?", Reply: terminal.Enter()}}},
			{Send: "show clock", Allow: terminal.RiskDisruptive},
			{Send: "show clock", Until: []terminal.Signature{terminal.Sig("ready", "Ready?")}},
			{Send: "show {{.name}}"},
		} {
			sc := terminal.Script{Name: "dialogue", Vars: map[string]string{"name": "clock"}, Steps: []terminal.ScriptStep{st, {Send: "show version"}}}
			if err := s.PreflightScript(ctx, sc); failure.Reason(err) != "ha_backup" {
				t.Fatalf("preflight on backup: %v", err)
			}
			if _, err := s.RunScript(ctx, sc); code(err) != failure.CodeUnsupported || failure.Reason(err) != "ha_backup" {
				t.Fatalf("script step %+v on backup: %v", st, err)
			}
		}
		if err := s.PreflightScript(ctx, ro); err != nil {
			return err
		}
		_, err := s.RunScript(ctx, ro)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestScriptValidatesModesBeforePolicy(t *testing.T) {
	t.Parallel()
	for name, st := range map[string]terminal.ScriptStep{
		"literal": {Send: "display clock", Mode: "unsupported-mode"},
		"dynamic": {Send: "display {{.field}}", Mode: "unsupported-mode"},
		"entry":   {Send: "display {{.field}}", RequireMode: "unsupported-mode"},
		"landing": {Send: "display {{.field}}", ExpectMode: "unsupported-mode"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			sc := terminal.Script{Name: "query", Steps: []terminal.ScriptStep{
				{Send: "display version", Capture: []terminal.Signature{terminal.Sig("key", "field=(?P<field>.+)")}},
				st,
			}}
			policy := func(_ context.Context, c connector.Check) error {
				if c.Op == connector.OpScript {
					t.Errorf("unsupported script reached %s", c.Phase)
					return errPolicy
				}
				return nil
			}
			script := slices.Concat(h3cLogin, bye(t, "h3c"))
			d := hooked(t, script, nil, policy)
			op, closed := d.Open(t.Context(), dev("h3c"), func(ctx context.Context, s *connector.Session) error {
				if err := s.PreflightScript(ctx, sc); failure.Reason(err) != "unknown_mode" {
					t.Fatalf("script preflight: %v", err)
				}
				res, err := s.RunScript(ctx, sc)
				if len(res.Steps) != 0 || !s.Healthy() {
					t.Error("invalid script changed the session")
				}
				return err
			})
			if code(op) != failure.CodeUnsupported || failure.Reason(op) != "unknown_mode" || closed != nil {
				t.Fatalf("script=%v, close=%v", op, closed)
			}
		})
	}
}

func TestScriptRequestLimit(t *testing.T) {
	t.Parallel()
	sc, err := script.Parse([]byte(`name: clock
steps:
  - send: display clock
    max_output: 4096
  - send: display clock
`))
	if err != nil {
		t.Fatal(err)
	}
	dialogue := append(slices.Clone(h3cLogin), reply("display clock\n", "display clock\r\n"+strings.Repeat("x", 128)+"\r\n<core-1>"))
	opErr, closeErr := dialer(t, dialogue).Open(t.Context(), dev("h3c"), func(ctx context.Context, s *connector.Session) error {
		b, err := budget.New(budget.Limits{Device: 64})
		if err != nil {
			return err
		}
		res, err := s.RunScript(budget.WithContext(ctx, b), sc)
		if code(err) != failure.CodeLimit || !errors.Is(err, expect.ErrBufferLimit) || s.Healthy() || len(res.Steps) != 1 || !res.Steps[0].Response.Sent || res.Steps[0].Response.Raw != "" {
			t.Fatalf("request budget: %v, steps %d", err, len(res.Steps))
		}
		return nil
	})
	if opErr != nil || closeErr != nil {
		t.Fatal(opErr, closeErr)
	}
}
