package driver_test

import (
	"errors"
	"testing"

	"github.com/gatework/expect"
	"github.com/gatework/net-connector/driver"
	"github.com/gatework/net-connector/terminal"
)

func TestBuildBaseInvalidGrammar(t *testing.T) {
	t.Parallel()
	g := terminal.Grammar{Prompts: []terminal.Prompt{{Mode: terminal.ModeUser, Expr: "("}}}
	b, err := driver.BuildBase("test", g)
	if !errors.Is(err, expect.ErrInvalidPattern) || b.Platform() != "" {
		t.Fatalf("invalid grammar returned platform %q, err %v", b.Platform(), err)
	}
}

func TestBaseConstructorPanic(t *testing.T) {
	t.Parallel()
	for name, build := range map[string]func(string, terminal.Grammar) driver.Base{
		"MustNewBase": driver.MustNewBase,
		"NewBase":     driver.NewBase,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			defer func() {
				if got := recover(); got != "driver: test grammar: terminal: grammar has no prompts" {
					t.Errorf("panic = %v", got)
				}
			}()
			build("test", terminal.Grammar{})
		})
	}
}

func TestDriverOwnsModeGraph(t *testing.T) {
	t.Parallel()
	g := terminal.Grammar{
		Prompts: []terminal.Prompt{
			{Mode: terminal.ModeUser, Expr: terminal.Host + ">"}, {Mode: terminal.ModePrivileged, Expr: terminal.Host + "#"},
		},
		Modes: []terminal.ModeSpec{{Mode: terminal.ModeUser, Exclude: []string{"(shell)"}}},
		Edges: []terminal.Edge{{
			From: terminal.ModeUser, To: terminal.ModePrivileged, Send: "enable",
			Password: []string{"Password:"}, Failed: []terminal.Signature{terminal.Sig("enable_failed", "Denied")},
		}},
	}
	base, err := driver.BuildBase("test", g)
	if err != nil {
		t.Fatal(err)
	}
	change := func(g terminal.Grammar) {
		g.Prompts[0].Expr = "replacement>"
		g.Modes[0].Exclude[0] = "(other)"
		g.Edges[0].Send = "other"
		g.Edges[0].Password[0] = "Other:"
		g.Edges[0].Failed[0].Pattern = "Other"
	}
	check := func(g terminal.Grammar, exclude string) {
		t.Helper()
		if g.Prompts[0].Expr != terminal.Host+">" || g.Modes[0].Exclude[0] != exclude ||
			g.Edges[0].Send != "enable" || g.Edges[0].Password[0] != "Password:" || g.Edges[0].Failed[0].Pattern != "Denied" {
			t.Errorf("mode graph = %+v", g)
		}
	}
	change(g)
	change(base.Grammar())
	check(base.Grammar(), "(shell)")

	var edited terminal.Grammar
	custom, err := driver.Override(base, func(g *terminal.Grammar) {
		g.Modes[0].Exclude[0] = "(custom)"
		edited = *g
	})
	if err != nil {
		t.Fatal(err)
	}
	change(edited)
	change(custom.Grammar())
	check(custom.Grammar(), "(custom)")
	check(base.Grammar(), "(shell)")
}
