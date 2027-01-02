package driver_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/gatework/expect"
	"github.com/gatework/net-connector/driver"
	"github.com/gatework/net-connector/terminal"
	"github.com/gatework/netops/v2/capture"
	"github.com/gatework/netops/v2/failure"
)

type captureReader struct{ testPlatform }

func (captureReader) ConfigSteps() []terminal.Command {
	return []terminal.Command{{Text: "show config"}}
}

func (captureReader) CleanConfig(rs []terminal.Response) (string, error) {
	return rs[0].Prompt, nil
}

func TestReadConfigPlanRecordedEvidence(t *testing.T) {
	t.Parallel()
	p, err := driver.ReadConfigPlan(captureReader{platform("test")})
	if err != nil {
		t.Fatal(err)
	}
	p.Commands()[0] = "other"
	const prompt = "member-a>"
	if got, err := p.Verify("show config", prompt, []string{"config"}); err != nil || got != prompt {
		t.Fatalf("recorded prompt = %q, %v", got, err)
	}
	if _, err := p.Verify("other", prompt, nil); !errors.Is(err, driver.ErrUnsupported) {
		t.Fatalf("different command: %v", err)
	}
	if _, err := (driver.ConfigPlan{}).Verify("", "", nil); !errors.Is(err, driver.ErrUnsupported) {
		t.Fatalf("zero plan: %v", err)
	}
}

func TestVerifyOutputRefusesFailedEvidence(t *testing.T) {
	t.Parallel()
	p, err := driver.ReadConfigPlan(captureReader{platform("test")})
	if err != nil {
		t.Fatal(err)
	}
	out := capture.Output{Command: "show config", Prompt: "member-a>", Raw: "show config\r\nconfig\r\nmember-a>"}
	if got, err := p.VerifyOutput(t.Context(), out); err != nil || got != out.Prompt {
		t.Fatalf("recorded output = %q, %v", got, err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if got, err := p.VerifyOutput(ctx, out); !errors.Is(err, context.Canceled) || got != "" {
		t.Fatalf("cancelled read = %q, %v", got, err)
	}
	out.Failure = failure.CodeClosed
	if got, err := p.VerifyOutput(t.Context(), out); failure.Primary(err) != out.Failure || got != "" {
		t.Fatalf("partial read = %q, %v", got, err)
	}
	out.Failure = "untrusted"
	if got, err := p.VerifyOutput(t.Context(), out); failure.Primary(err) != failure.CodeInvalid || got != "" || strings.Contains(err.Error(), "untrusted") {
		t.Fatalf("invalid failure = %q, %v", got, err)
	}
}

type guardedReader struct {
	captureReader
	steps []terminal.Command
}

func (r guardedReader) ConfigSteps() []terminal.Command { return r.steps }
func (guardedReader) ConfigBodyStep(i int) bool         { return i == 1 }

func TestRecordedConfigResponseLimit(t *testing.T) {
	t.Parallel()
	const command, prompt = "show config", "member-a>"
	plan, err := driver.ReadConfigPlan(guardedReader{
		captureReader: captureReader{platform("test")},
		steps:         []terminal.Command{{Text: command, MaxOutput: 5}},
	})
	if err != nil {
		t.Fatal(err)
	}
	// The decoded body is five UTF-8 bytes including the line separator.
	if got, err := plan.Verify(command, prompt, []string{"a", "中"}); err != nil || got != prompt {
		t.Fatalf("exact limit: %q, %v", got, err)
	}
	for _, body := range [][]string{{"ab", "中"}, {"a", "", "中"}} {
		got, err := plan.Verify(command, prompt, body)
		if got != "" || failure.Primary(err) != failure.CodeLimit || !errors.Is(err, expect.ErrOutputLimit) {
			t.Fatalf("oversized recording accepted: %q, %v", got, err)
		}
	}
}

func TestLivePlanBindsOrderedEvidence(t *testing.T) {
	t.Parallel()
	steps := []terminal.Command{{Text: "guard", Fail: []terminal.Signature{terminal.Sig("fault", "^fault$")}}, {Text: "show config"}, {Text: "guard"}}
	plan, err := driver.ReadConfigPlan(guardedReader{captureReader{platform("test")}, steps})
	if err != nil {
		t.Fatal(err)
	}
	steps[0].Text = "other"
	steps[0].Fail[0].Reason = "other"
	plan.Steps()[0].Fail[0].Reason = "edited"
	if got := plan.Steps()[0]; got.Text != "guard" || got.Fail[0].Reason != "fault" {
		t.Fatal("shared steps")
	}
	if plan.BodyStep(-1) || plan.BodyStep(0) || !plan.BodyStep(1) || plan.BodyStep(2) || plan.BodyStep(3) {
		t.Fatal("wrong scope")
	}
	if _, err := plan.Verify("show config", "prompt", nil); !errors.Is(err, driver.ErrUnsupported) {
		t.Fatal("replayed guarded read", err)
	}
	if _, err := plan.VerifyOutput(t.Context(), capture.Output{Command: "show config", Raw: "config"}); !errors.Is(err, driver.ErrUnsupported) {
		t.Fatal("replayed guarded output", err)
	}
	guard := terminal.Response{Command: "guard", Prompt: "ok", Verdict: terminal.Accepted}
	body := terminal.Response{Command: "show config", Verdict: terminal.Accepted}
	if got, err := plan.CleanConfig([]terminal.Response{guard, body, guard}); err != nil || got != "ok" {
		t.Fatal(got, err)
	}
	for _, rs := range [][]terminal.Response{{guard, body}, {guard, guard, body}, {guard, body, {}}, {guard, body, {Command: "guard", Verdict: terminal.Unanswered}}, {guard, body, {Command: "guard", Verdict: terminal.Rejected}}} {
		if text, err := plan.CleanConfig(rs); err == nil || text != "" {
			t.Fatalf("unverified config %q", text)
		}
	}
}

func TestReplayablePlanRefusesSensitiveSteps(t *testing.T) {
	t.Parallel()
	plan, err := driver.ReadConfigPlan(guardedReader{captureReader{platform("test")}, []terminal.Command{{Text: "show private", Sensitive: true}}})
	if !errors.Is(err, driver.ErrUnsupported) || len(plan.Commands()) != 0 {
		t.Error("sensitive configuration command exposed")
	}
}
