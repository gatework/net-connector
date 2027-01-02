package terminal_test

import (
	"testing"
	"time"

	"github.com/gatework/net-connector/connectortest"
	"github.com/gatework/net-connector/terminal"
	"github.com/gatework/netops/v2/failure"
)

const modeTcl terminal.Mode = "tcl"

// tclGrammar declares an explicit graph like scrapli's IOS-XE privilege
// levels: exec, privileged (enable with a password), config and tclsh.
// The privileged prompt also matches "sw1(tcl)#", so it excludes "(tcl)".
func tclGrammar() terminal.Grammar {
	g := grammar()
	g.Prompts = []terminal.Prompt{
		{Mode: terminal.ModeConfig, Expr: terminal.Host + `\(config\)#`},
		{Mode: terminal.ModePrivileged, Expr: terminal.Host + `[^\s>]*#`},
		{Mode: modeTcl, Expr: terminal.Host + `\(tcl\)#`},
		{Mode: terminal.ModeUser, Expr: terminal.Host + `>`},
		{Mode: "rommon", Expr: `rommon \d+ >`},
	}
	g.Modes = []terminal.ModeSpec{{Mode: terminal.ModePrivileged, Exclude: []string{"(tcl)", "(config)"}}}
	g.Edges = []terminal.Edge{
		{From: terminal.ModeUser, To: terminal.ModePrivileged, Send: "enable", Password: []string{`(?i)password:`}},
		{From: terminal.ModePrivileged, To: terminal.ModeUser, Send: "disable"},
		{From: terminal.ModePrivileged, To: terminal.ModeConfig, Send: "configure terminal"},
		{From: terminal.ModeConfig, To: terminal.ModePrivileged, Send: "end"},
		{From: terminal.ModePrivileged, To: modeTcl, Send: "tclsh"},
		{From: modeTcl, To: terminal.ModePrivileged, Send: "tclquit"},
	}
	g.Default = terminal.ModePrivileged
	return g
}

func graphSession(t *testing.T, g terminal.Grammar, script ...connectortest.Step) *terminal.Session {
	t.Helper()
	stream, _ := connectortest.Start(t, script...)
	s, err := terminal.New(stream, g, creds(), terminal.Options{Timeout: 2 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

var graphLogin = []connectortest.Step{
	connectortest.Send("\r\nsw1>"),
	connectortest.Reply("enable\n", "enable\r\nPassword: "),
	connectortest.Reply("en4ble\n", "\r\nsw1#"),
	connectortest.Reply("terminal length 0\n", "terminal length 0\r\nsw1#"),
}

func graphSteps(more ...connectortest.Step) []connectortest.Step {
	return append(append([]connectortest.Step{}, graphLogin...), more...)
}

func TestGraphRoutes(t *testing.T) {
	t.Parallel()
	s := graphSession(t, tclGrammar(), graphSteps(
		connectortest.Reply("tclsh\n", "tclsh\r\nsw1(tcl)#"),
		// tcl → privileged → config: two hops, planned again after each.
		connectortest.Reply("tclquit\n", "tclquit\r\nsw1#"),
		connectortest.Reply("configure terminal\n", "configure terminal\r\nsw1(config)#"),
		// config → privileged → user.
		connectortest.Reply("end\n", "end\r\nsw1#"),
		connectortest.Reply("disable\n", "disable\r\nsw1>"),
	)...)
	ctx := t.Context()
	if err := s.Login(ctx); err != nil || s.Mode() != terminal.ModePrivileged {
		t.Fatalf("login: %v %v", err, s.Mode())
	}
	for _, m := range []terminal.Mode{modeTcl, terminal.ModeConfig, terminal.ModeUser} {
		if err := s.Enter(ctx, m); err != nil || s.Mode() != m {
			t.Fatalf("enter %s: %v, at %s", m, err, s.Mode())
		}
	}
	if !s.ModeConfiguring(terminal.ModeConfig) || s.ModeConfiguring(modeTcl) {
		t.Error("configuring modes")
	}
}

func TestGraphRefusals(t *testing.T) {
	t.Parallel()
	s := graphSession(t, tclGrammar(), graphSteps(
		// The device answers "configure terminal" without changing mode.
		connectortest.Reply("configure terminal\n", "configure terminal\r\nsw1#"),
	)...)
	ctx := t.Context()
	if err := s.Login(ctx); err != nil {
		t.Fatal(err)
	}
	if err := s.Enter(ctx, "shell"); failure.Reason(err) != "unknown_mode" {
		t.Errorf("unknown mode: %v", err)
	}
	if err := s.Enter(ctx, "rommon"); failure.Reason(err) != "no_path" {
		t.Errorf("unreachable mode: %v", err)
	}
	if err := s.Enter(ctx, terminal.ModeConfig); failure.Reason(err) != "unexpected_mode" || !s.Healthy() {
		t.Errorf("wrong landing: %v healthy=%v", err, s.Healthy())
	}
}

func TestGraphUsesSelectedCredential(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		secret terminal.Secret
		want   string
	}{
		{name: "username", secret: terminal.SecretUsername, want: "admin"},
		{name: "login password", secret: terminal.SecretPassword, want: "s3cret"},
		{name: "enable password", secret: terminal.SecretEnable, want: "en4ble"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			g := tclGrammar()
			g.Preparation = nil
			g.Edges[0].Secret = tc.secret
			s := graphSession(t, g, connectortest.Send("sw1>"),
				connectortest.Reply("enable\n", "Password: "),
				connectortest.Reply(tc.want+"\n", "\r\nsw1#"))
			if err := s.Login(t.Context()); err != nil || s.Mode() != terminal.ModePrivileged {
				t.Fatalf("login = %v, mode = %v", err, s.Mode())
			}
		})
	}
}

func TestGraphChecksPasswordEdgeDestination(t *testing.T) {
	t.Parallel()
	s := graphSession(t, tclGrammar(),
		connectortest.Send("sw1>"),
		connectortest.Reply("enable\n", "enable\r\nPassword: "),
		connectortest.Reply("en4ble\n", "\r\nsw1(config)#"),
	)
	err := s.Login(t.Context())
	if code(err) != failure.CodeProtocol || failure.Reason(err) != "unexpected_mode" {
		t.Fatalf("wrong landing after enable: %v", err)
	}
	if s.Mode() != terminal.ModeConfig {
		t.Fatalf("mode = %v, want config", s.Mode())
	}
}

func TestGraphChecksFailureOnEveryLine(t *testing.T) {
	t.Parallel()
	g := tclGrammar()
	g.Edges[2].Failed = []terminal.Signature{terminal.Sig("busy", "^Session unavailable")}
	s := graphSession(t, g, graphSteps(
		connectortest.Reply("configure terminal\n", "configure terminal\r\nnotice\r\nSession unavailable\r\nsw1#"),
	)...)
	if err := s.Login(t.Context()); err != nil {
		t.Fatal(err)
	}
	err := s.Enter(t.Context(), terminal.ModeConfig)
	if code(err) != failure.CodeRejected || failure.Reason(err) != "busy" {
		t.Fatalf("mode transition: %v", err)
	}
}

func TestGraphValidation(t *testing.T) {
	t.Parallel()
	for name, edit := range map[string]func(*terminal.Grammar){
		"unknown credential": func(g *terminal.Grammar) { g.Edges[0].Secret = terminal.Secret(255) },
		"edge to a mode without prompt": func(g *terminal.Grammar) {
			g.Edges = append(g.Edges, terminal.Edge{From: terminal.ModePrivileged, To: "shell", Send: "start shell"})
		},
		"edge without command": func(g *terminal.Grammar) {
			g.Edges = append(g.Edges, terminal.Edge{From: terminal.ModeUser, To: modeTcl})
		},
		"password pattern matches empty input": func(g *terminal.Grammar) {
			g.Edges[0].Password = []string{"x*"}
		},
		"default without prompt": func(g *terminal.Grammar) { g.Default = "shell" },
		"spec without prompt":    func(g *terminal.Grammar) { g.Modes = append(g.Modes, terminal.ModeSpec{Mode: "shell"}) },
		"repeated spec":          func(g *terminal.Grammar) { g.Modes = append(g.Modes, g.Modes[0]) },
		"conflicting spec": func(g *terminal.Grammar) {
			g.Modes = append(g.Modes, terminal.ModeSpec{Mode: terminal.ModePrivileged, Configuring: true})
		},
	} {
		g := tclGrammar()
		edit(&g)
		if err := g.Validate(); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestGraphAllowsSeveralPromptsForOneMode(t *testing.T) {
	t.Parallel()
	g := tclGrammar()
	g.Prompts = append(g.Prompts, terminal.Prompt{Mode: terminal.ModePrivileged, Expr: terminal.Host + "\\$"})
	if err := g.Validate(); err != nil {
		t.Fatal(err)
	}
}

func TestGraphConfigRequirementUsesDeclaredRole(t *testing.T) {
	t.Parallel()
	g := grammar()
	g.Privilege, g.Preparation = nil, nil
	g.Config = terminal.ConfigMode{}
	// This platform explicitly treats the subview prompt as operational.
	g.Modes = []terminal.ModeSpec{{Mode: terminal.ModeConfigSub, Configuring: false}}
	s := graphSession(t, g, connectortest.Send("sw1(config-if)#"))
	if err := s.Login(t.Context()); err != nil {
		t.Fatal(err)
	}
	if s.Mode() != terminal.ModeConfigSub || s.Configuring() {
		t.Fatal("unexpected initial view")
	}
	if err := s.Enter(t.Context(), terminal.ModeConfigSub); code(err) != failure.CodeUnsupported {
		t.Errorf("unreachable configuration accepted: %v", err)
	}
	r, err := s.Run(t.Context(), terminal.Command{Text: "description uplink", RequireMode: terminal.ModeConfigSub})
	if code(err) != failure.CodeProtocol || failure.Reason(err) != "unexpected_mode" || r.Sent || !s.Healthy() {
		t.Fatalf("mode check: %v, sent=%v", err, r.Sent)
	}
}

func TestGraphPasswordSharesAuthenticationBudget(t *testing.T) {
	t.Parallel()
	for _, source := range []string{"ssh", "cli"} {
		t.Run(source, func(t *testing.T) {
			t.Parallel()
			g := tclGrammar()
			g.Preparation = nil
			g.Edges[0].Secret = terminal.SecretPassword
			c := creds()
			c.PasswordUsed = source == "ssh"
			dialog := []connectortest.Step{connectortest.Send("sw1>")}
			if !c.PasswordUsed {
				dialog = []connectortest.Step{connectortest.Send("Password: "), connectortest.Reply("s3cret\n", "\r\nsw1>")}
			}
			dialog = append(dialog, connectortest.Reply("enable\n", "Password: "))
			stream, _ := connectortest.Start(t, dialog...)
			s, err := terminal.New(stream, g, c, terminal.Options{Timeout: time.Second, PromptSettle: -1})
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			if err := s.Login(t.Context()); code(err) != failure.CodeAuth || s.Healthy() {
				t.Fatalf("second password challenge: %v healthy=%v", err, s.Healthy())
			}
		})
	}
}
