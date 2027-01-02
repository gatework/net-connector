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
