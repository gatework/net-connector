package terminal_test

import (
	"context"
	"errors"
	"net/netip"
	"strings"
	"testing"
	"testing/synctest"

	"github.com/gatework/netops/v2/secret"

	"github.com/gatework/expect"
	"github.com/gatework/net-connector/connectortest"
	"github.com/gatework/net-connector/terminal"
	"github.com/gatework/netops/v2/budget"
	"github.com/gatework/netops/v2/failure"
)

func TestSensitiveDialogueBoundary(t *testing.T) {
	t.Parallel()
	const marker = "fixture-token-373"
	for _, sep := range []string{"\r\n", "x\b", "\x1b[0m", " "} {
		var rec memoryRecording
		const text = "description " + marker
		stream, _ := connectortest.Start(t, steps(
			connectortest.Reply("show\n", "show\r\nordinary\r\nsw1#"),
			connectortest.Reply(text+"\n", "description "+sep+marker+"\r\n% Invalid input detected\r\nsw1#"),
		)...)
		s, err := terminal.New(stream, grammar(), creds(), terminal.Options{Recorder: rec.open, PromptSettle: -1})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = s.Close() })
		if err = s.Login(t.Context()); err != nil {
			t.Fatal(err)
		}
		first, err := s.Run(t.Context(), terminal.Command{Text: "show"})
		if err != nil || first.Text() != "ordinary" {
			t.Fatal("ordinary query lost", err)
		}
		r, err := s.Run(t.Context(), terminal.Command{Text: text, Sensitive: true})
		if err != nil || r.OK() || r.Reason() != terminal.ReasonInvalidInput || !r.Sent {
			t.Fatal("verdict or write proof lost", err)
		}
		if err = s.Close(); err != nil {
			t.Fatal(err)
		}
		if r.Raw != "" || len(r.Body) != 0 || strings.Contains(rec.text(), marker) || !strings.Contains(rec.text(), "ordinary") {
			t.Fatal("sensitive dialogue exposed or ordinary recording lost")
		}
	}
}

func TestSessionSecretsStayOutOfResponses(t *testing.T) {
	t.Parallel()
	script := steps(connectortest.Reply("show\n", "show\r\ns3"), connectortest.Send("cret en4ble\r\nsw1#"))
	script[3].Send = "s3cret\r\nsw1>"
	s, _ := session(t, script...)
	if err := s.Login(t.Context()); err != nil {
		t.Fatal(err)
	}
	r, err := s.Run(t.Context(), terminal.Command{Text: "show"})
	if err != nil || !r.OK() {
		t.Fatal(err)
	}
	for _, text := range []string{s.Banner(), r.Raw, r.Text()} {
		if strings.Contains(text, "s3cret") || strings.Contains(text, "en4ble") {
			t.Fatal("session credential visible")
		}
	}
}

func TestRenderedOutputBound(t *testing.T) {
	t.Parallel()
	for _, payload := range []string{strings.Repeat("\xffA", 40), strings.Repeat("\xc3\xe8\xca\xf6", 15)} {
		for _, shared := range []bool{false, true} {
			s, _ := session(t, steps(connectortest.Reply("show\n", payload+"\r\nsw1#"))...)
			if err := s.Login(t.Context()); err != nil {
				t.Fatal(err)
			}
			ctx := t.Context()
			b, err := budget.New(budget.Limits{InFlight: 90, Device: 500})
			if err != nil {
				t.Fatal(err)
			}
			if shared {
				ctx = budget.WithContext(ctx, b)
			}
			r, err := s.Run(ctx, terminal.Command{Text: "show", MaxOutput: 90})
			if code(err) != failure.CodeLimit || !errors.Is(err, expect.ErrOutputLimit) || !r.Sent || r.Verdict != terminal.Unanswered || r.Raw != "" || len(r.Body) > 0 {
				t.Fatalf("oversized decoded result, size %d, code %s, sent %t", len(r.Raw), code(err), r.Sent)
			}
			host := netip.Addr{}
			n, release, err := b.TryAcquire(ctx, host, 90)
			if err != nil || n != 90 || b.Remaining(host) != 500 {
				t.Fatal("charge or reservation remained", err)
			}
			release()
		}
	}
}

func TestRenderedByteBoundary(t *testing.T) {
	t.Parallel()
	const expected = "描述\nsw1#"
	for _, payload := range []string{"描述", "\xc3\xe8\xca\xf6"} {
		for _, limit := range []int{len(expected) - 1, len(expected), len(expected) + 1} {
			stream, _ := connectortest.Start(t, steps(connectortest.Reply("show\n", payload+"\nsw1#"))...)
			s, err := terminal.New(stream, grammar(), creds(), terminal.Options{PromptSettle: -1})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = s.Close() })
			if err = s.Login(t.Context()); err != nil {
				t.Fatal(err)
			}
			r, err := s.Run(t.Context(), terminal.Command{Text: "show", MaxOutput: int64(limit)})
			if limit < len(expected) {
				if code(err) != failure.CodeLimit || !r.Sent || r.OK() || r.Raw != "" {
					t.Fatal("byte bound ignored", err)
				}
			} else if err != nil || !r.OK() || r.Raw != expected {
				t.Fatal("valid boundary dropped", err)
			}
		}
	}
}

func TestInterruptedSensitiveDialogue(t *testing.T) {
	for _, disconnect := range []bool{true, false} {
		synctest.Test(t, func(t *testing.T) {
			const marker = "session-fixture"
			const text = "description " + marker
			rec := memoryRecording{closeErr: errors.New("private close")}
			stream, _ := connectortest.Start(t, steps(connectortest.Step{Want: text + "\n", Send: "description\r\n" + marker, Close: disconnect})...)
			s, err := terminal.New(stream, grammar(), creds(), terminal.Options{Recorder: rec.open})
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			if err = s.Login(t.Context()); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			done := make(chan struct{})
			var r terminal.Response
			go func() { defer close(done); r, err = s.Run(ctx, terminal.Command{Text: text, Sensitive: true}) }()
			synctest.Wait()
			if !disconnect {
				cancel()
			}
			<-done
			if err == nil || strings.Contains(err.Error(), marker) || !r.Sent || r.Verdict != terminal.Unanswered || r.Raw != "" || len(r.Body) > 0 {
				t.Fatal("lost pending write proof or exposed response")
			}
			if err := s.Close(); !errors.Is(err, rec.closeErr) || rec.closes != 1 || strings.Contains(rec.text(), marker) {
				t.Fatal("incomplete recording cleanup")
			}
		})
	}
}

func TestReplyValuesRemainProtected(t *testing.T) {
	t.Parallel()
	const value = "s3cret-overlap"
	s, _ := session(t, steps(
		connectortest.Reply("copy\n", "Password: "),
		connectortest.Reply(value+"\n", "done\r\nsw1#"),
		connectortest.Reply("show\n", "s3cret-\x1b[0moverlap\r\nsw1#"),
	)...)
	if err := s.Login(t.Context()); err != nil {
		t.Fatal(err)
	}
	rule := terminal.Rule{Name: "confirm", Pattern: "Password:", Reply: terminal.Reply{Value: secret.New(value)}}
	if _, err := s.Run(t.Context(), terminal.Command{Text: "copy", Rules: []terminal.Rule{rule}}); err != nil {
		t.Fatal(err)
	}
	r, err := s.Run(t.Context(), terminal.Command{Text: "show"})
	if err != nil || r.Text() != secret.Mask || strings.Contains(r.Raw, "overlap") {
		t.Fatal("subsequent response exposed registered value", err)
	}
}

func TestEvidenceUsesPrivateBody(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, expression, reject string
		want                     failure.Code
	}{
		{"rejection wins", "ready", "state=s3cret", failure.CodeRejected},
		{"positive proof", "state=s3cret", "", failure.CodeUnset},
		{"mask is not proof", "REDACTED", "", failure.CodeUnconfirmed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			const answer = "ready\r\nstate=s3cret\r\nsw1#"
			s, _ := session(t, steps(
				connectortest.Reply("verify\n", answer),
				connectortest.Reply("verify\n", answer),
				connectortest.Reply("verify\n", answer),
			)...)
			if err := s.Login(t.Context()); err != nil {
				t.Fatal(err)
			}
			yes := []terminal.Signature{terminal.Sig("ready", tc.expression)}
			var no []terminal.Signature
			if tc.reject != "" {
				no = []terminal.Signature{terminal.Sig("denied", tc.reject)}
			}
			check := func(r terminal.Response, err error) {
				t.Helper()
				if code(err) != tc.want || !r.Sent || strings.Contains(r.Raw, "s3cret") || !strings.Contains(r.Text(), secret.Mask) {
					t.Errorf("wrong decision or unprotected response, got %v, want %v", err, tc.want)
				}
			}
			p := terminal.Procedure{Name: "verify", Steps: []terminal.Command{{Text: "verify"}}, Success: yes, Failure: no}
			rec, err := s.Execute(t.Context(), p)
			check(rec.Responses[0], err)
			p.Success, p.Failure = nil, nil
			p.Evidence = map[int]terminal.StepEvidence{0: {Success: yes, Failure: no}}
			rec, err = s.Execute(t.Context(), p)
			check(rec.Responses[0], err)
			res, err := s.RunScript(t.Context(), terminal.Script{Name: "verify", Steps: []terminal.ScriptStep{{Send: "verify", Expect: yes, Reject: no}}})
			check(res.Steps[0].Response, err)
		})
	}
}

func TestProtectedCapturesNeverLeaveTheStep(t *testing.T) {
	t.Parallel()
	for _, expr := range []string{"value=(?P<data>.+)", "value=s3(?P<data>cr)et", "(?P<data>REDACTED)"} {
		t.Run(expr, func(t *testing.T) {
			t.Parallel()
			const answer = "value=s3cret\r\nsw1#"
			s, _ := session(t, steps(connectortest.Reply("test\n", answer), connectortest.Reply("test\n", answer), connectortest.Reply("test\n", answer))...)
			if err := s.Login(t.Context()); err != nil {
				t.Fatal(err)
			}
			capture := []terminal.Signature{terminal.Sig("matched", expr)}
			p := terminal.Procedure{Name: "test", Steps: []terminal.Command{{Text: "test"}}, Success: capture}
			rec, err := s.Execute(t.Context(), p)
			if code(err) != failure.CodeUnconfirmed || rec.Evidence != "" || len(rec.Values) != 0 {
				t.Errorf("protected evidence escaped, err=%v", err)
			}
			p.Steps[0].Capture = capture
			p.Steps = append(p.Steps, terminal.Command{Text: "use {data}"})
			rec, err = s.Execute(t.Context(), p)
			if code(err) != failure.CodeUnconfirmed || len(rec.Responses) != 1 || len(rec.Values) != 0 {
				t.Errorf("protected capture used by procedure, err=%v", err)
			}
			sc := terminal.Script{Name: "test", Vars: map[string]string{"data": "old"}, Steps: []terminal.ScriptStep{
				{Send: "test", Capture: capture}, {Send: "use {{.data}}"},
			}}
			result, err := s.RunScript(t.Context(), sc)
			if code(err) != failure.CodeUnconfirmed || len(result.Steps) != 1 || len(result.Vars) != 0 {
				t.Errorf("protected capture used by script, err=%v", err)
			}
		})
	}
}
