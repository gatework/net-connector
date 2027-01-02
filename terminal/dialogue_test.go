package terminal_test

import (
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gatework/net-connector/connectortest"
	"github.com/gatework/net-connector/terminal"
	"github.com/gatework/netops/v2/failure"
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
	sc := copyScript()
	sc.Steps[0].RequireMode = terminal.ModePrivileged
	sc.Steps[2].ExpectMode = terminal.ModePrivileged
	res, err := s.RunScript(t.Context(), sc)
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

func TestScriptUntilCannotContinueAtPrompt(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, output string
		pattern      string
		reason       terminal.Reason
	}{
		{name: "missing question", output: "unavailable", reason: terminal.ReasonNoUntil},
		{name: "question in output", output: "Destination?", reason: terminal.ReasonNoUntil},
		{name: "rejected command", output: "% Invalid input detected", reason: terminal.ReasonInvalidInput},
		{name: "matches prompt", output: "complete", pattern: `sw1#`, reason: terminal.ReasonNoUntil},
		{name: "includes prompt", output: "complete", pattern: `(?s)complete.*#`, reason: terminal.ReasonNoUntil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			s, _ := session(t, steps(
				connectortest.Reply("copy running-config tftp:\n", "copy running-config tftp:\r\n"+tc.output+"\r\nsw1#"),
				connectortest.Reply("show clock\n", "show clock\r\nUTC\r\nsw1#"),
			)...)
			if err := s.Login(t.Context()); err != nil {
				t.Fatal(err)
			}
			sc := copyScript()
			pattern := tc.pattern
			if pattern == "" {
				pattern = `(?im)Destination\?|Confirm\?`
			}
			sc.Steps[0].Until = []terminal.Signature{terminal.Sig("destination", pattern)}
			sc.Steps[0].Continue = true
			res, err := s.RunScript(t.Context(), sc)
			if failure.Reason(err) != string(tc.reason) || len(res.Steps) != 1 || res.Failed != 1 {
				t.Fatalf("steps = %d, failed = %d, error = %v", len(res.Steps), res.Failed, err)
			}
			if r, err := s.Run(t.Context(), terminal.Command{Text: "show clock"}); err != nil || r.Text() != "UTC" {
				t.Fatalf("next command: %q, %v", r.Text(), err)
			}
		})
	}
}

func TestScriptUntilPreservesQuestionPriority(t *testing.T) {
	t.Parallel()
	s, _ := session(t, steps(
		connectortest.Reply("copy running-config tftp:\n", "Proceed with reload? [confirm]"),
		connectortest.Reply("\x03", "\r\nsw1#"),
		connectortest.Reply("next\n", "ok\r\nsw1#"),
	)...)
	if err := s.Login(t.Context()); err != nil {
		t.Fatal(err)
	}
	sc := copyScript()
	// The grammar's disruptive question starts before this suffix.
	sc.Steps[0].Rules = []terminal.Rule{{
		Name: "suffix", Pattern: "\\[confirm\\]", Reply: terminal.Enter(),
	}}
	res, err := s.RunScript(t.Context(), sc)
	if code(err) != failure.CodeInteraction || failure.Reason(err) != string(terminal.ReasonDisruptive) || len(res.Steps) != 1 {
		t.Fatalf("steps = %d, error = %v", len(res.Steps), err)
	}
	if r, err := s.Run(t.Context(), terminal.Command{Text: "next"}); err != nil || r.Text() != "ok" {
		t.Fatalf("next command: %q, %v", r.Text(), err)
	}
}

func TestScriptUntilControlsCapturePublication(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, ending string
		confirmed    bool
	}{
		{"prompt", "sw1#", false},
		{"question", "Destination?", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dialogue := steps(connectortest.Reply("status\n", "port=eth1\r\n"+tc.ending))
			if tc.confirmed {
				dialogue = append(dialogue, connectortest.Reply("eth1\n", "done\r\nsw1#"))
			}
			s, _ := session(t, append(dialogue, connectortest.Reply("show clock\n", "UTC\r\nsw1#"))...)
			if err := s.Login(t.Context()); err != nil {
				t.Fatal(err)
			}
			res, err := s.RunScript(t.Context(), terminal.Script{
				Name: "select", Vars: map[string]string{"port": "old", "other": "keep"},
				Steps: []terminal.ScriptStep{{
					Send: "status", Continue: true,
					Expect:  []terminal.Signature{terminal.Sig("candidate", "port=")},
					Capture: []terminal.Signature{terminal.Sig("port", "port=(?P<port>eth[0-9]+)")},
					Until:   []terminal.Signature{terminal.Sig("destination", "Destination\\?")},
				}, {Send: "{{.port}}"}},
			})
			if len(res.Steps) == 0 || res.Steps[0].Evidence != "candidate" || res.Vars["other"] != "keep" {
				t.Fatalf("missing evidence or unrelated variable: %+v, %v", res, err)
			}
			port, published := res.Vars["port"]
			if tc.confirmed {
				if err != nil || res.Failed != 0 || len(res.Steps) != 2 || port != "eth1" {
					t.Errorf("confirmed dialogue: %+v, %v", res, err)
				}
			} else if code(err) != failure.CodeUnconfirmed || res.Steps[0].Reason != terminal.ReasonNoUntil ||
				res.Failed != 1 || len(res.Steps) != 1 || published {
				t.Errorf("missing question: %+v, %v", res, err)
			}
			if r, err := s.Run(t.Context(), terminal.Command{Text: "show clock"}); err != nil || r.Text() != "UTC" {
				t.Fatalf("next command: %q, %v", r.Text(), err)
			}
		})
	}
}

func TestScriptUntilSharesCommandRules(t *testing.T) {
	t.Parallel()
	s, _ := session(t, steps(
		connectortest.Reply("copy running-config tftp:\n", "copy running-config tftp:\r\n--More--"),
		connectortest.Reply(" ", "\r\nUse defaults? [Y/N]"),
		connectortest.Reply("N\n", "\r\nAddress or name of remote host []? "),
		connectortest.Reply("192.0.2.9\n", "192.0.2.9\r\nDestination filename [sw1-confg]? "),
		connectortest.Reply("sw1.cfg\n", "sw1.cfg\r\n4123 bytes copied\r\nsw1#"),
	)...)
	if err := s.Login(t.Context()); err != nil {
		t.Fatal(err)
	}
	sc := copyScript()
	sc.Steps[0].Rules = []terminal.Rule{{
		Name: "defaults", Pattern: "Use defaults\\? \\[Y/N\\]", Reply: terminal.Answer("N"),
	}}
	res, err := s.RunScript(t.Context(), sc)
	if err != nil || len(res.Steps) != 3 {
		t.Fatalf("steps = %d, error = %v", len(res.Steps), err)
	}
	first := res.Steps[0]
	if first.Evidence != "remote_host" || !slices.Equal(first.Response.Answered, []string{"defaults"}) {
		t.Fatalf("evidence = %q, answers = %v", first.Evidence, first.Response.Answered)
	}
}

func TestScriptAbortsOnce(t *testing.T) {
	for _, tc := range []struct {
		name  string
		until bool
	}{
		{name: "awaiting question", until: true},
		{name: "awaiting prompt"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s, _ := session(t, steps(
					connectortest.Reply("copy running-config tftp:\n", "Address or name of remote host []? "),
					connectortest.Reply("192.0.2.9\n", "Unexpected [confirm]"),
					connectortest.Reply("\x03", "\r\nsw1#"),
					connectortest.Reply("show clock\n", "show clock\r\nUTC\r\nsw1#"),
				)...)
				if err := s.Login(t.Context()); err != nil {
					t.Fatal(err)
				}
				sc := copyScript()
				if !tc.until {
					sc.Steps = sc.Steps[:2]
					sc.Steps[1].Until = nil
				}
				_, err := s.RunScript(t.Context(), sc)
				if code(err) != failure.CodeInteraction || !s.Healthy() {
					t.Fatalf("error = %v, healthy = %t", err, s.Healthy())
				}
				if _, err := s.Run(t.Context(), terminal.Command{Text: "show clock"}); err != nil {
					t.Fatal(err)
				}
			})
		})
	}
}

func TestScriptUntilIdleTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, _ := session(t, steps(
			connectortest.Reply("copy running-config tftp:\n", "waiting"),
			connectortest.Reply("\x03", "\r\nsw1#"),
		)...)
		if err := s.Login(t.Context()); err != nil {
			t.Fatal(err)
		}
		sc := copyScript()
		sc.Steps[0].Idle = 100 * time.Millisecond
		_, err := s.RunScript(t.Context(), sc)
		if failure.Reason(err) != string(terminal.ReasonStalled) || !s.Healthy() {
			t.Fatalf("error = %v, healthy = %t", err, s.Healthy())
		}
	})
}

func TestScriptStepTimeoutIncludesModeChange(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, _ := session(t, steps(
			connectortest.Step{Want: "configure terminal\n", Wait: 600 * time.Millisecond, Send: "\r\nsw1(config)#"},
			connectortest.Reply("vlan 8\n", ""),
		)...)
		if err := s.Login(t.Context()); err != nil {
			t.Fatal(err)
		}
		start := time.Now()
		_, err := s.RunScript(t.Context(), terminal.Script{Name: "change", Steps: []terminal.ScriptStep{
			{Send: "vlan 8", Mode: terminal.ModeConfig, Timeout: time.Second},
		}})
		if code(err) != failure.CodeTimeout || time.Since(start) != time.Second || s.Healthy() {
			t.Fatalf("step took %s, error = %v, healthy = %t", time.Since(start), err, s.Healthy())
		}
	})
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

func TestScriptValidatesLaterStepsBeforeSending(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		step terminal.ScriptStep
	}{
		{name: "invalid initial value", step: terminal.ScriptStep{Send: "show {{.name}}"}},
		{name: "empty evidence", step: terminal.ScriptStep{Send: "show", Expect: []terminal.Signature{terminal.Sig("ok", "(ok)?")}}},
		{name: "unnamed capture", step: terminal.ScriptStep{Send: "show", Capture: []terminal.Signature{terminal.Sig("name", "(ok)")}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			sc := terminal.Script{
				Name:  "bad step",
				Vars:  map[string]string{"name": "two\nlines"},
				Steps: []terminal.ScriptStep{{Send: "first"}, tc.step},
			}
			if err := sc.Validate(); err == nil {
				t.Fatal("accepted invalid second step")
			}
		})
	}
}

func TestScriptRequiresPositiveEvidence(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		step   terminal.ScriptStep
		reason terminal.Reason
	}{
		{
			name:   "zero width match",
			step:   terminal.ScriptStep{Send: "status", Expect: []terminal.Signature{terminal.Sig("ok", "\\b")}},
			reason: terminal.ReasonNoEvidence,
		},
		{
			name:   "missing named capture",
			step:   terminal.ScriptStep{Send: "status", Capture: []terminal.Signature{terminal.Sig("name", "^(?P<name>[0-9]+)|none$")}},
			reason: terminal.ReasonNoCapture,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			s, _ := session(t, steps(connectortest.Reply("status\n", "status\r\nnone\r\nsw1#"))...)
			if err := s.Login(t.Context()); err != nil {
				t.Fatal(err)
			}
			res, err := s.RunScript(t.Context(), terminal.Script{
				Name:  "status",
				Vars:  map[string]string{"name": "stale"},
				Steps: []terminal.ScriptStep{tc.step, {Send: "show {{.name}}"}},
			})
			if code(err) != failure.CodeUnconfirmed || failure.Reason(err) != string(tc.reason) || len(res.Steps) != 1 {
				t.Fatalf("steps = %d, error = %v", len(res.Steps), err)
			}
		})
	}
}

func TestScriptUntilValidation(t *testing.T) {
	t.Parallel()
	empty := copyScript()
	empty.Steps[1].Until = []terminal.Signature{terminal.Sig("empty", "x*")}
	if err := empty.Validate(); err == nil {
		t.Error("until matching empty input accepted")
	}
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
	answer := copyScript()
	answer.Steps[1].RequireMode = terminal.ModePrivileged
	if err := answer.Validate(); err == nil {
		t.Error("an answer cannot require a starting prompt")
	}
	question := copyScript()
	question.Steps[0].ExpectMode = terminal.ModePrivileged
	if err := question.Validate(); err == nil {
		t.Error("an until step cannot require a final prompt")
	}
}
