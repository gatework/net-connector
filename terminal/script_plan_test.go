package terminal_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/gatework/net-connector/connectortest"
	"github.com/gatework/net-connector/terminal"
	"github.com/gatework/netops/v2/failure"
	"github.com/gatework/netops/v2/secret"
)

func TestScriptPlanFormatting(t *testing.T) {
	t.Parallel()
	const marker = "private-script-fixture"
	plan, err := (terminal.Script{
		Name:  "format",
		Vars:  map[string]string{"value": marker},
		Steps: []terminal.ScriptStep{{Send: "description {{.value}}", Sensitive: true}},
	}).Compile()
	if err != nil {
		t.Fatal(err)
	}
	if plan.Checks()[0].Text != secret.Mask || strings.Contains(fmt.Sprintf("%v %+v %#v", plan, plan, plan), marker) {
		t.Error("script plan exposed a sensitive value")
	}
}

func TestScriptRejectsProcedureOnlyEvidence(t *testing.T) {
	t.Parallel()
	proof := []terminal.Signature{{Reason: "done", Pattern: "done", ConsistentLines: true}}
	for name, st := range map[string]terminal.ScriptStep{
		"expect": {Send: "copy", Expect: proof},
		"until":  {Send: "copy", Until: proof},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			sc := terminal.Script{Name: "copy", Steps: []terminal.ScriptStep{{Send: "first"}, st, {Send: "last"}}}
			if sc.Validate() == nil {
				t.Error("validation accepted procedure-only evidence")
			}
			if _, err := sc.Compile(); err == nil {
				t.Error("compiled script with procedure-only evidence")
			}
			s, _ := session(t, steps(connectortest.Reply("next\n", "ok\r\nsw1#"))...)
			if err := s.Login(t.Context()); err != nil {
				t.Fatal(err)
			}
			if res, err := s.RunScript(t.Context(), sc); code(err) != failure.CodeInvalid || len(res.Steps) != 0 {
				t.Fatalf("steps = %d, error = %v", len(res.Steps), err)
			}
			if r, err := s.Run(t.Context(), terminal.Command{Text: "next"}); err != nil || r.Text() != "ok" {
				t.Fatalf("next command: %q, %v", r.Text(), err)
			}
		})
	}
}

func TestScriptConflictingCaptures(t *testing.T) {
	t.Parallel()
	s, _ := session(t, steps(connectortest.Reply("lookup\n", "port=eth1/eth2\r\nsw1#"))...)
	if err := s.Login(t.Context()); err != nil {
		t.Fatal(err)
	}
	sc := terminal.Script{Name: "lookup", Vars: map[string]string{"port": "old"}, Steps: []terminal.ScriptStep{
		{Send: "lookup", Capture: []terminal.Signature{terminal.Sig("port", "port=(?P<port>eth[0-9]+)/(?P<port>eth[0-9]+)")}},
		{Send: "show {{.port}}"},
	}}
	res, err := s.RunScript(t.Context(), sc)
	if code(err) != failure.CodeUnconfirmed || failure.Reason(err) != string(terminal.ReasonNoCapture) ||
		len(res.Steps) != 1 || res.Failed != 1 || len(res.Vars) != 0 {
		t.Fatalf("steps = %d, failed = %d, vars = %d, error = %v", len(res.Steps), res.Failed, len(res.Vars), err)
	}
}

func TestScriptChecksModeBeforeSendingAndPublishing(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, output string
		require      terminal.Mode
		want         failure.Code
	}{
		{"wrong entry", "", terminal.ModeConfig, failure.CodeProtocol},
		{"unexpected exit", "port=eth1", terminal.ModePrivileged, failure.CodeProtocol},
		{"rejected at wrong mode", "% Invalid input detected", terminal.ModePrivileged, failure.CodeRejected},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dialogue := steps()
			if tc.output != "" {
				dialogue = append(dialogue, connectortest.Reply("change\n", tc.output+"\r\nsw1#"))
			}
			s, _ := session(t, append(dialogue, connectortest.Reply("next\n", "ok\r\nsw1#"))...)
			if err := s.Login(t.Context()); err != nil {
				t.Fatal(err)
			}
			res, err := s.RunScript(t.Context(), terminal.Script{Name: "change", Vars: map[string]string{"port": "old"}, Steps: []terminal.ScriptStep{
				{Send: "change", RequireMode: tc.require, ExpectMode: terminal.ModeConfigSub, Continue: true,
					Expect:  []terminal.Signature{terminal.Sig("accepted", "port=")},
					Capture: []terminal.Signature{terminal.Sig("port", "port=(?P<port>eth[0-9]+)")}},
				{Send: "must not run", Mode: terminal.ModeConfig},
			}})
			if code(err) != tc.want || res.Failed != 1 || len(res.Steps) != 1 || len(res.Vars) != 0 {
				t.Fatalf("steps=%d failed=%d vars=%d err=%v", len(res.Steps), res.Failed, len(res.Vars), err)
			}
			step := res.Steps[0]
			if step.Response.Sent != (tc.output != "") || step.Failure != tc.want ||
				tc.want == failure.CodeProtocol && step.Reason != "unexpected_mode" ||
				step.Response.OK() && step.Evidence != "accepted" {
				t.Errorf("mode failure lost evidence: %+v", step)
			}
			if r, err := s.Run(t.Context(), terminal.Command{Text: "next"}); err != nil || r.Text() != "ok" {
				t.Fatalf("next command: %q, %v", r.Text(), err)
			}
		})
	}
}

func TestScriptPlanBindsPlaceholdersOnce(t *testing.T) {
	t.Parallel()
	sc := terminal.Script{Name: "query", Vars: map[string]string{"part": "{{.other}}", "other": "clock", "empty": ""},
		Steps: []terminal.ScriptStep{{Send: "show {{.empty}}{{ .part }} {{.other}}{{.other}} {{literal}}"}}}
	plan, err := sc.Compile()
	if err != nil {
		t.Fatal(err)
	}
	const text = "show {{.other}} clockclock {{literal}}"
	if checks := plan.Checks(); len(checks) != 1 || checks[0].Text != text {
		t.Fatalf("preview = %v", checks)
	}
	sc.Vars["other"] = "different"
	s, _ := session(t, steps(connectortest.Reply(text+"\n", "ok\r\nsw1#"))...)
	if err := s.Login(t.Context()); err != nil {
		t.Fatal(err)
	}
	res, err := s.RunScriptPlan(t.Context(), plan)
	if err != nil || len(res.Steps) != 1 || res.Steps[0].Command != text {
		t.Fatalf("steps=%d err=%v", len(res.Steps), err)
	}
}

func TestValidateScriptPlan(t *testing.T) {
	t.Parallel()
	s, _ := session(t, steps(connectortest.Reply("show\n", "done\r\nsw1#"))...)
	if err := s.ValidateScriptPlan(terminal.ScriptPlan{}); code(err) != failure.CodeInvalid {
		t.Fatalf("zero plan: %v", err)
	}
	if err := s.Login(t.Context()); err != nil {
		t.Fatal(err)
	}
	for _, mode := range []terminal.Mode{"unknown", terminal.ModePrivileged} {
		plan, err := (terminal.Script{Name: "query", Steps: []terminal.ScriptStep{{Send: "show", Mode: mode}}}).Compile()
		if err != nil {
			t.Fatal(err)
		}
		validation := s.ValidateScriptPlan(plan)
		res, err := s.RunScriptPlan(t.Context(), plan)
		if mode == terminal.ModePrivileged {
			if validation != nil || err != nil || len(res.Steps) != 1 || !res.Steps[0].OK() {
				t.Fatalf("valid plan: validation=%v, execution=%v", validation, err)
			}
		} else if code(validation) != failure.CodeUnsupported || code(err) != failure.CodeUnsupported || len(res.Steps) != 0 {
			t.Fatalf("unknown mode: validation=%v, execution=%v", validation, err)
		}
	}
}

// A later answer can appear in an earlier reply. Neither the recording
// nor the first command's captures should ever expose that value.
func TestPlansProtectLaterReplyValues(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{"procedure", "script"} {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			const marker = "reply-fixture-733"
			var recording memoryRecording
			stream, _ := connectortest.Start(t, connectortest.Send("sw1#"),
				connectortest.Reply("lookup\n", "value="+marker+"\r\nsw1#"))
			g := grammar()
			g.Preparation = nil
			guards := 0
			s, err := terminal.New(stream, g, creds(), terminal.Options{
				PromptSettle: -1, Recorder: recording.open,
				Guard: func(context.Context, terminal.CommandCheck) error {
					guards++
					if guards > 1 {
						return errors.New("unexpected second command")
					}
					return nil
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			if err := s.Login(t.Context()); err != nil {
				t.Fatal(err)
			}
			capture := []terminal.Signature{terminal.Sig("value", "value=(?P<data>.+)")}
			rules := []terminal.Rule{{Name: "confirm", Pattern: "Confirm:", Reply: terminal.Reply{Value: secret.New(marker)}}}
			var first terminal.Response
			if kind == "procedure" {
				var rec terminal.Receipt
				rec, err = s.Execute(t.Context(), terminal.Procedure{
					Name: "lookup", Steps: []terminal.Command{
						{Text: "lookup", Capture: capture}, {Text: "use {data}", Rules: rules},
					},
					Success: []terminal.Signature{terminal.Sig("ok", "done")},
				})
				if len(rec.Responses) != 1 || rec.Evidence != "" || len(rec.Values) != 0 {
					t.Fatal("unexpected procedure evidence")
				}
				first = rec.Responses[0]
			} else {
				var res terminal.ScriptResult
				res, err = s.RunScript(t.Context(), terminal.Script{
					Name: "lookup", Steps: []terminal.ScriptStep{
						{Send: "lookup", Capture: capture}, {Send: "use {{.data}}", Rules: rules},
					},
				})
				if len(res.Steps) != 1 || res.Failed != 1 || len(res.Vars) != 0 {
					t.Fatal("unexpected script bindings or steps")
				}
				first = res.Steps[0].Response
			}
			if code(err) != failure.CodeUnconfirmed || failure.Reason(err) != string(terminal.ReasonNoCapture) || guards != 1 {
				t.Errorf("capture did not stop the plan: %v, guards=%d", err, guards)
			}
			if err := s.Close(); err != nil {
				t.Fatal(err)
			}
			log := recording.text()
			if first.Text() != "value="+secret.Mask || strings.Contains(first.Raw, marker) || !strings.Contains(log, "value=") || strings.Contains(log, marker) {
				t.Error("first response or recording exposed a later reply value")
			}
		})
	}
}
