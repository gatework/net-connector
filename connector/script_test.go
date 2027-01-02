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
			{Send: "show clock", Rules: []terminal.Rule{{Name: "continue", Pattern: "Continue?", Reply: terminal.Enter()}}},
			{Send: "show clock", Allow: terminal.RiskDisruptive},
			{Send: "show clock", Until: []terminal.Signature{terminal.Sig("ready", "Ready?")}},
			{Send: "show {{.name}}"},
		} {
			sc := terminal.Script{Name: "dialogue", Vars: map[string]string{"name": "clock"}, Steps: []terminal.ScriptStep{st, {Send: "show version"}}}
			if _, err := s.RunScript(ctx, sc); code(err) != failure.CodeUnsupported || failure.Reason(err) != "ha_backup" {
				t.Fatalf("script step %+v on backup: %v", st, err)
			}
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
	for _, command := range []string{"display clock", "display {{.field}}"} {
		t.Run(command, func(t *testing.T) {
			t.Parallel()
			sc := terminal.Script{Name: "query", Steps: []terminal.ScriptStep{
				{Send: "display version", Capture: []terminal.Signature{terminal.Sig("key", "field=(?P<field>.+)")}},
				{Send: command, Mode: "unsupported-mode"},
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
