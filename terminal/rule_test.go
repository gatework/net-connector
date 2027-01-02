package terminal_test

import (
	"strings"
	"testing"

	"github.com/gatework/net-connector/connectortest"
	"github.com/gatework/net-connector/terminal"
	"github.com/gatework/netops/v2/failure"
	"github.com/gatework/netops/v2/secret"
)

func TestCommandValidatesReplies(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		reply terminal.Reply
		limit int
		valid bool
	}{
		{"enter", terminal.Enter(), 0, true},
		{"space", terminal.Key(" "), 1, true},
		{"bounded", terminal.Answer("Y"), 2, true},
		{"password", terminal.Reply{Secret: terminal.SecretPassword}, 1, true},
		{"value", terminal.Reply{Value: secret.New("private")}, 0, true},
		{"multiline", terminal.Answer("Y\nnext"), 1, false},
		{"raw return", terminal.Key("Y\rnext"), 1, false},
		{"raw control", terminal.Key("\x00"), 1, false},
		{"invalid UTF-8", terminal.Answer("\xff"), 1, false},
		{"unbounded", terminal.Enter(), -1, false},
		{"repeated credential", terminal.Reply{Secret: terminal.SecretEnable}, 2, false},
		{"repeated value", terminal.Reply{Value: secret.New("private")}, 2, false},
		{"multiline value", terminal.Reply{Value: secret.New("private\nnext")}, 1, false},
		{"mixed text", terminal.Reply{Text: "Y", Secret: terminal.SecretEnable}, 1, false},
		{"mixed credentials", terminal.Reply{Value: secret.New("private"), Secret: terminal.SecretEnable}, 1, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			rule := terminal.Rule{Name: "answer", Pattern: "question", Reply: tc.reply, Limit: tc.limit}
			err := (terminal.Command{Text: "test", Rules: []terminal.Rule{rule}}).Validate()
			if (err == nil) != tc.valid || err != nil && strings.Contains(err.Error(), "private") {
				t.Fatalf("valid = %t, want %t, error = %v", err == nil, tc.valid, err)
			}
		})
	}
}

func TestGrammarLimitsAutomaticReplies(t *testing.T) {
	t.Parallel()
	for name, edit := range map[string]func(*terminal.Grammar){
		"pager credential":  func(g *terminal.Grammar) { g.Pager[0].Reply = terminal.Reply{Secret: terminal.SecretEnable} },
		"banner credential": func(g *terminal.Grammar) { g.Login.Banner[0].Reply = terminal.Reply{Secret: terminal.SecretPassword} },
		"expired unlimited": func(g *terminal.Grammar) { g.Login.Expired[0].Limit = -1 },
		"grammar unlimited": func(g *terminal.Grammar) { g.Rules[0].Limit = -1 },
		"grammar value":     func(g *terminal.Grammar) { g.Rules[0].Reply = terminal.Reply{Value: secret.New("private")} },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			g := grammar()
			edit(&g)
			if err := g.Validate(); err == nil {
				t.Fatal("accepted invalid grammar rule")
			}
		})
	}
}

func TestPagerHonorsLimit(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		limit int
		key   string
	}{
		{"default", 0, "\x03"},
		{"once", 1, "\x03"},
		{"twice", 2, " "},
		{"unlimited", -1, " "},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			g := grammar()
			g.Pager[0].Limit = tc.limit
			g.Preparation = nil
			stream, _ := connectortest.Start(t,
				connectortest.Send("sw1#"),
				connectortest.Reply("show\n", "page 1\r\n--More--"),
				connectortest.Reply(" ", "\r\npage 2\r\n--More--"),
				connectortest.Reply(tc.key, "\r\nsw1#"),
				connectortest.Reply("next\n", "ok\r\nsw1#"))
			s, err := terminal.New(stream, g, creds(), terminal.Options{PromptSettle: -1})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = s.Close() })
			if err := s.Login(t.Context()); err != nil {
				t.Fatal(err)
			}
			_, err = s.Run(t.Context(), terminal.Command{Text: "show"})
			if tc.key == " " && err != nil || tc.key != " " && code(err) != failure.CodeInteraction {
				t.Fatalf("pager limit %d: %v", tc.limit, err)
			}
			if r, err := s.Run(t.Context(), terminal.Command{Text: "next"}); err != nil || r.Text() != "ok" {
				t.Fatalf("next command: %q, %v", r.Text(), err)
			}
		})
	}
}

func TestRunDoesNotResendCredentialUnderAnotherRule(t *testing.T) {
	t.Parallel()
	s, _ := session(t, steps(
		connectortest.Reply("copy\n", "First password:"),
		connectortest.Reply("s3cret\n", "Second password:"),
		connectortest.Reply("\x03", "\r\nsw1#"),
		connectortest.Reply("next\n", "ok\r\nsw1#"),
	)...)
	if err := s.Login(t.Context()); err != nil {
		t.Fatal(err)
	}
	r := terminal.Reply{Secret: terminal.SecretPassword}
	_, err := s.Run(t.Context(), terminal.Command{Text: "copy", Rules: []terminal.Rule{
		{Name: "first", Pattern: "First password:", Reply: r},
		{Name: "second", Pattern: "Second password:", Reply: r},
	}})
	if code(err) != failure.CodeInteraction || failure.Reason(err) != string(terminal.ReasonUnanswered) {
		t.Fatalf("second question: %v", err)
	}
	if r, err := s.Run(t.Context(), terminal.Command{Text: "next"}); err != nil || r.Text() != "ok" {
		t.Fatalf("next command: %q, %v", r.Text(), err)
	}
}

func TestRunPrefersPromptToMatchingReply(t *testing.T) {
	t.Parallel()
	s, _ := session(t, steps(
		connectortest.Reply("show\n", "show\r\nstatus complete\r\nsw1#"),
		connectortest.Reply("next\n", "ok\r\nsw1#"),
	)...)
	if err := s.Login(t.Context()); err != nil {
		t.Fatal(err)
	}
	cmd := terminal.Command{Text: "show", Rules: []terminal.Rule{{
		Name: "confirm", Pattern: `(?s)status.*#`, Reply: terminal.Answer("Y"),
	}}}
	r, err := s.Run(t.Context(), cmd)
	if err != nil || r.Text() != "status complete" || len(r.Answered) != 0 {
		t.Fatalf("response %q, answers %v, error %v", r.Text(), r.Answered, err)
	}
	if r, err := s.Run(t.Context(), terminal.Command{Text: "next"}); err != nil || r.Text() != "ok" {
		t.Fatalf("next command: %q, %v", r.Text(), err)
	}
}

func TestRunMasksReplyCredentialEcho(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		reply terminal.Reply
		echo  string
	}{
		{"password", terminal.Reply{Secret: terminal.SecretPassword}, "s3cret"},
		{"enable", terminal.Reply{Secret: terminal.SecretEnable}, "en4ble"},
		{"value", terminal.Reply{Value: secret.New("private")}, "private"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			s, _ := session(t, steps(
				connectortest.Reply("copy\n", "copy\r\nPassword: "),
				connectortest.Reply(tc.echo+"\n", tc.echo+"\r\nsaved\r\nsw1#"),
			)...)
			if err := s.Login(t.Context()); err != nil {
				t.Fatal(err)
			}
			rule := terminal.Rule{Name: "password", Pattern: "Password:", Reply: tc.reply}
			r, err := s.Run(t.Context(), terminal.Command{Text: "copy", Rules: []terminal.Rule{rule}})
			if err != nil || !r.OK() {
				t.Fatalf("copy failed: %v", err)
			}
			if strings.Contains(r.Raw, tc.echo) || strings.Contains(r.Text(), tc.echo) ||
				!strings.Contains(r.Raw, secret.Mask) || !strings.HasSuffix(r.Text(), "saved") {
				t.Fatal("credential echo was not masked or normal output was lost")
			}
		})
	}
}
