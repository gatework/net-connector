package terminal_test

import (
	"slices"
	"strings"
	"testing"

	"github.com/gatework/expect/record"
	"github.com/gatework/net-connector/connectortest"
	"github.com/gatework/net-connector/terminal"
)

func TestRunMatchesAcrossLongLinesAndReadBoundaries(t *testing.T) {
	t.Parallel()
	const query = "show detail"
	const firstLine = "approval begins"
	longLine := strings.Repeat("x", 128<<10)
	for _, ending := range []string{"\n", "\r", "\r\n"} {
		t.Run(strings.NewReplacer("\r", "CR", "\n", "LF").Replace(ending), func(t *testing.T) {
			t.Parallel()
			g := terminal.Grammar{
				Prompts: []terminal.Prompt{{Mode: terminal.ModeUser, Expr: terminal.Host + ">"}},
				Pager: []terminal.Rule{{
					Name: "more", Pattern: `(?i)(?:^|[\r\n])--More--`, Reply: terminal.Key(" "),
				}},
			}
			stream, _ := connectortest.Start(t,
				connectortest.Send("box>"),
				// A hostname and prompt suffix in a long data line is still output.
				connectortest.Reply(query+"\n", query+"\r\n"+longLine+"box>"),
				connectortest.Send(ending+"--Mo"),
				connectortest.Send("re--"),
				connectortest.Reply(" ", "\r\n"+firstLine+"\r\n"),
				connectortest.Send(longLine),
				connectortest.Send("\r\ncontinue [Y/N]"),
				connectortest.Reply("N\n", "\r\ndone"+ending+"bo"),
				connectortest.Send("x>"),
			)
			s, err := terminal.New(stream, g, terminal.Credentials{}, terminal.Options{Recorder: record.Disabled()})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = s.Close() })
			if err := s.Login(t.Context()); err != nil {
				t.Fatal(err)
			}
			response, err := s.Run(t.Context(), terminal.Command{Text: query, Rules: []terminal.Rule{{
				Name: "approval", Pattern: `(?s)approval begins\r\nx+\r\ncontinue \[Y/N\]`, Reply: terminal.Answer("N"),
			}}})
			if err != nil || !response.OK() || response.Prompt != "box>" ||
				!slices.Equal(response.Answered, []string{"approval"}) ||
				!slices.Equal(response.Body, []string{longLine + "box>", firstLine, longLine, "continue [Y/N]", "done"}) {
				t.Fatalf("matched prompt %q, body lines %d, answers %v, error %v", response.Prompt, len(response.Body), response.Answered, err)
			}
		})
	}
}

func TestGrammarValidatesAutomaticActions(t *testing.T) {
	t.Parallel()
	for name, edit := range map[string]func(*terminal.Grammar){
		"preparation": func(g *terminal.Grammar) { g.Preparation = []string{"valid", "two\nlines"} },
		"logout":      func(g *terminal.Grammar) { g.Logout = "two\nlines" },
		"enter":       func(g *terminal.Grammar) { g.Config.Enter = "two\nlines" },
		"leave":       func(g *terminal.Grammar) { g.Config.Leave = "two\nlines" },
		"pager":       func(g *terminal.Grammar) { g.Pager[0].Risk = terminal.RiskDisruptive },
		"banner":      func(g *terminal.Grammar) { g.Login.Banner[0].Risk = terminal.RiskDisruptive },
		"expired":     func(g *terminal.Grammar) { g.Login.Expired[0].Risk = terminal.RiskDisruptive },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			g := grammar()
			edit(&g)
			if err := g.Validate(); err == nil {
				t.Fatal("accepted invalid automatic action")
			}
		})
	}
}

func TestGrammarRejectsEmptyStreamMatches(t *testing.T) {
	t.Parallel()
	prompts := []terminal.Prompt{{Mode: terminal.ModeUser, Expr: terminal.Host + ">"}}
	for _, g := range []terminal.Grammar{
		{Prompts: []terminal.Prompt{{Mode: terminal.ModeUser, Expr: `x*`}}},
		{Prompts: prompts, Questions: []string{`x*`}},
		{Prompts: prompts, Rules: []terminal.Rule{{Name: "empty", Pattern: `x*`}}},
	} {
		if err := g.Validate(); err == nil {
			t.Error("accepted a stream pattern that can match empty input")
		}
	}
}

func TestRuleAlternativesMatchOnlyAtEnd(t *testing.T) {
	t.Parallel()
	s, _ := session(t, steps(
		connectortest.Reply("show log\n", "show log\r\nproceed or cancel was logged\r\nsw1#"),
		connectortest.Reply("query\n", "query\r\nproceed  "),
		connectortest.Reply("N\n", "\r\ndone\r\nsw1#"),
	)...)
	if err := s.Login(t.Context()); err != nil {
		t.Fatal(err)
	}
	rules := []terminal.Rule{{Name: "decline", Pattern: "(?im)proceed|continue", Reply: terminal.Answer("N")}}
	r, err := s.Run(t.Context(), terminal.Command{Text: "show log", Rules: rules})
	if err != nil || len(r.Answered) != 0 || r.Text() != "proceed or cancel was logged" {
		t.Fatalf("ordinary output: answers = %v, body = %q, error = %v", r.Answered, r.Text(), err)
	}
	r, err = s.Run(t.Context(), terminal.Command{Text: "query", Rules: rules})
	if err != nil || !slices.Equal(r.Answered, []string{"decline"}) {
		t.Fatalf("pending question: answers = %v, error = %v", r.Answered, err)
	}
}
