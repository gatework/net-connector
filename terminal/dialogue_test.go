package terminal_test

import (
	"testing"

	"github.com/gatework/net-connector/connectortest"
	"github.com/gatework/net-connector/terminal"
	"github.com/gatework/netops/failure"
)

// Command.Fail adds to the grammar's errors for one call.
func TestCommandFail(t *testing.T) {
	t.Parallel()
	s, _ := session(t, steps(
		connectortest.Reply("copy flash:a.bin tftp://192.0.2.9/a.bin\n", "copy flash:a.bin tftp://192.0.2.9/a.bin\r\n%Error opening tftp://192.0.2.9/a.bin (Timed out)\r\nsw1#"),
		connectortest.Reply("show clok\n", "show clok\r\n% Invalid input detected at '^' marker.\r\nsw1#"),
	)...)
	if err := s.Login(t.Context()); err != nil {
		t.Fatal(err)
	}
	fail := []terminal.Signature{terminal.Sig("copy_failed", `^%Error opening`)}
	r, err := s.Run(t.Context(), terminal.Command{Text: "copy flash:a.bin tftp://192.0.2.9/a.bin", Fail: fail})
	if err != nil || r.OK() || r.Reason() != "copy_failed" {
		t.Fatalf("copy: %+v %v", r.Issues, err)
	}
	r, err = s.Run(t.Context(), terminal.Command{Text: "show clok", Fail: fail})
	if err != nil || r.Reason() != terminal.ReasonInvalidInput {
		t.Fatalf("grammar errors still apply: %+v %v", r.Issues, err)
	}
	if _, err := s.Run(t.Context(), terminal.Command{Text: "x", Fail: []terminal.Signature{{Pattern: "y"}}}); code(err) != failure.CodeInvalid {
		t.Fatalf("fail without reason: %v", err)
	}
}

func copyScript() terminal.Script {
	return terminal.Script{Name: "copy", Steps: []terminal.ScriptStep{
		{Send: "copy running-config tftp:", Until: []terminal.Signature{terminal.Sig("remote_host", `Address or name of remote host \[[^\]]*\]\?\s*$`)}},
		{Send: "192.0.2.9", Until: []terminal.Signature{terminal.Sig("destination", `Destination filename \[[^\]]*\]\?\s*$`)}},
		{Send: "sw1.cfg", Expect: []terminal.Signature{terminal.Sig("file_sent", `(?m)^\d+ bytes copied`)}},
	}}
}

// Until steps carry a dialogue that never returns to a prompt in between.
func TestScriptUntilDialogue(t *testing.T) {
	t.Parallel()
	s, _ := session(t, steps(
		connectortest.Reply("copy running-config tftp:\n", "copy running-config tftp:\r\nAddress or name of remote host []? "),
		connectortest.Reply("192.0.2.9\n", "192.0.2.9\r\nDestination filename [sw1-confg]? "),
		connectortest.Reply("sw1.cfg\n", "sw1.cfg\r\n!!\r\n4123 bytes copied in 0.512 secs\r\nsw1#"),
	)...)
	if err := s.Login(t.Context()); err != nil {
		t.Fatal(err)
	}
	res, err := s.RunScript(t.Context(), copyScript())
	if err != nil || len(res.Steps) != 3 || res.Steps[0].Evidence != "remote_host" || res.Steps[1].Evidence != "destination" || res.Steps[2].Evidence != "file_sent" {
		t.Fatalf("result = %+v %v", res, err)
	}
	if !s.Healthy() || s.Prompt() != "sw1#" {
		t.Fatalf("session after dialogue: healthy=%v prompt=%q", s.Healthy(), s.Prompt())
	}
}

// A dialogue that does not happen fails the step; the device is back at
// its prompt, so the session stays usable.
func TestScriptUntilNotSeen(t *testing.T) {
	t.Parallel()
	s, _ := session(t, steps(
		connectortest.Reply("copy running-config tftp:\n", "copy running-config tftp:\r\n% TFTP is disabled\r\nsw1#"),
	)...)
	if err := s.Login(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, err := s.RunScript(t.Context(), copyScript()); failure.Reason(err) != string(terminal.ReasonNoUntil) || !s.Healthy() {
		t.Fatalf("err = %v healthy=%v", err, s.Healthy())
	}
}

// A step failing inside a dialogue aborts it and waits for the prompt.
func TestScriptDialogueFailureResyncs(t *testing.T) {
	t.Parallel()
	s, _ := session(t, steps(
		connectortest.Reply("copy running-config tftp:\n", "copy running-config tftp:\r\nAddress or name of remote host []? "),
		connectortest.Reply("192.0.2.9\n", "192.0.2.9\r\n%Error parsing filename\r\n"),
		connectortest.Reply("\x03", "\r\nsw1#"),
	)...)
	if err := s.Login(t.Context()); err != nil {
		t.Fatal(err)
	}
	sc := copyScript()
	sc.Steps[1].Until = append(sc.Steps[1].Until, terminal.Sig("copy_error", `(?m)^%Error[^\r\n]*\r?\n$`))
	sc.Steps[1].Fail = []terminal.Signature{terminal.Sig("copy_error", `^%Error`)}
	if _, err := s.RunScript(t.Context(), sc); failure.Reason(err) != "copy_error" || !s.Healthy() {
		t.Fatalf("err = %v healthy=%v", err, s.Healthy())
	}
}

func TestScriptUntilValidation(t *testing.T) {
	t.Parallel()
	last := terminal.Script{Name: "x", Steps: []terminal.ScriptStep{{Send: "a", Until: []terminal.Signature{terminal.Sig("q", `\?`)}}}}
	if err := last.Validate(); err == nil {
		t.Error("until on the last step accepted")
	}
	mode := terminal.Script{Name: "x", Steps: []terminal.ScriptStep{
		{Send: "a", Until: []terminal.Signature{terminal.Sig("q", `\?`)}},
		{Send: "b", Mode: terminal.ModeConfig},
	}}
	if err := mode.Validate(); err == nil {
		t.Error("mode change inside a dialogue accepted")
	}
}
