package terminal

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/gatework/expect"
	"github.com/gatework/netops/v2/failure"
)

// ModeSpec declares what a mode is, beyond the prompts that show it.
type ModeSpec struct {
	Mode Mode
	// Configuring marks a configuration mode: reads leave it, writes may
	// need it. The well-known ModeConfig and ModeConfigSub are configuring
	// unless declared otherwise.
	Configuring bool
	// Exclude are substrings that disqualify a prompt from this mode, for
	// prompts another mode's expression also matches (scrapli's
	// not_contains, such as IOS "(tcl)").
	Exclude []string
}

// Edge is one way from mode From to mode To, like scrapli's escalate and
// deescalate.
type Edge struct {
	From Mode
	// To is the mode the edge reaches. Empty means it leaves to whichever
	// non-configuring mode the device returns to ("end", "return").
	To Mode
	// Send is the command that takes the edge.
	Send string
	// Password are prompts answered with Secret, once (an "enable"
	// password). A second prompt, or staying in From, fails the edge.
	Password []string
	// Secret is the credential Password prompts get; zero means the
	// enable password.
	Secret Secret
	// Failed are output lines that fail the edge.
	Failed []Signature
}

// edge is a compiled Edge.
type edge struct {
	Edge
	pass   []expect.Pattern
	failed []Signature
	// loose edges come from the Privilege and Config fields: they only
	// promise to enter or leave configuration, not an exact mode.
	loose bool
}

func compileEdge(e Edge) (edge, error) {
	if e.Secret > SecretEnable {
		return edge{}, fmt.Errorf("terminal: edge %s→%s: unknown credential", e.From, e.To)
	}
	if e.Secret == NoSecret {
		e.Secret = SecretEnable
	}
	if err := validateLine(e.Send); err != nil {
		return edge{}, fmt.Errorf("terminal: edge %s→%s: %w", e.From, e.To, err)
	}
	pass, err := compileStreamPatterns(e.Password)
	if err != nil {
		return edge{}, err
	}
	failed, err := compileSigs(e.Failed)
	if err != nil {
		return edge{}, err
	}
	return edge{Edge: e, pass: pass, failed: failed}, nil
}

// modeOperational is the internal target "any non-configuring mode".
const modeOperational Mode = "\x00operational"

// graph is the compiled mode graph of a grammar.
type graph struct {
	modes   []Mode // modes that have a prompt, in prompt order
	specs   map[Mode]ModeSpec
	edges   []edge
	dflt    Mode
	derived bool // built from Privilege and Config, keeps their leniency
}

func (gr *graph) configuring(m Mode) bool {
	if sp, ok := gr.specs[m]; ok {
		return sp.Configuring
	}
	return m.Configuring()
}

// satisfies reports whether being in mode at satisfies a request for m.
// ModeConfigSub asks for any configuring mode.
func (gr *graph) satisfies(at, m Mode) bool {
	if m == ModeConfigSub {
		return gr.configuring(at)
	}
	return m == ModeAny || m == at || m == modeOperational && !gr.configuring(at)
}

// next returns the first edge of a shortest path from at to a mode that
// satisfies m. A leaving edge reaches every non-configuring mode.
func (gr *graph) next(at, m Mode) (edge, bool) {
	type node struct {
		mode  Mode
		first int
	}
	seen := map[Mode]bool{at: true}
	queue := []node{{mode: at, first: -1}}
	for len(queue) > 0 {
		n := queue[0]
		queue = queue[1:]
		for i, e := range gr.edges {
			if e.From != n.mode {
				continue
			}
			first := n.first
			if first < 0 {
				first = i
			}
			targets := []Mode{e.To}
			if e.To == "" {
				targets = slices.DeleteFunc(slices.Clone(gr.modes), gr.configuring)
			}
			for _, t := range targets {
				if gr.satisfies(t, m) {
					return gr.edges[first], true
				}
				if !seen[t] {
					seen[t] = true
					queue = append(queue, node{mode: t, first: first})
				}
			}
		}
	}
	return edge{}, false
}

// compileGraph builds the mode graph from the grammar's Modes, Edges and
// Default, or derives it from Privilege and Config.
func compileGraph(g Grammar) (*graph, error) {
	gr := &graph{specs: map[Mode]ModeSpec{}}
	for _, p := range g.Prompts {
		if p.Mode == ModeAny {
			return nil, fmt.Errorf("terminal: prompt %q has no mode", p.Expr)
		}
		if !slices.Contains(gr.modes, p.Mode) {
			gr.modes = append(gr.modes, p.Mode)
		}
	}
	has := func(m Mode) bool { return slices.Contains(gr.modes, m) }
	for _, sp := range g.Modes {
		if !has(sp.Mode) {
			return nil, fmt.Errorf("terminal: mode %s has no prompt", sp.Mode)
		}
		if _, ok := gr.specs[sp.Mode]; ok {
			return nil, fmt.Errorf("terminal: duplicate mode %s", sp.Mode)
		}
		gr.specs[sp.Mode] = sp
	}
	var enable edge
	if p := g.Privilege; p != nil {
		var err error
		enable, err = compileEdge(Edge{
			From: p.From, To: ModePrivileged, Send: p.Command,
			Secret: SecretEnable, Password: p.Password, Failed: p.Failed,
		})
		if err != nil {
			return nil, err
		}
	}
	if len(g.Edges) == 0 {
		gr.derive(g, enable)
		return gr, nil
	}
	for _, e := range g.Edges {
		if !has(e.From) || e.To != "" && !has(e.To) || e.From == e.To {
			return nil, fmt.Errorf("terminal: edge %s→%s needs two distinct modes with prompts", e.From, e.To)
		}
		ce, err := compileEdge(e)
		if err != nil {
			return nil, err
		}
		gr.edges = append(gr.edges, ce)
	}
	if g.Default != ModeAny && !has(g.Default) {
		return nil, fmt.Errorf("terminal: default mode %s has no prompt", g.Default)
	}
	gr.dflt = g.Default
	return gr, nil
}

// derive builds the graph the Privilege and Config fields describe:
// escalation from Privilege.From to privileged, Config.Enter from every
// operational mode that needs no escalation, Config.Leave from every
// configuring mode.
func (gr *graph) derive(g Grammar, enable edge) {
	gr.derived = true
	p := g.Privilege
	if p != nil {
		gr.edges = append(gr.edges, enable)
		gr.dflt = ModePrivileged
	}
	for _, m := range gr.modes {
		switch {
		case gr.configuring(m):
			if g.Config.Leave != "" {
				gr.edges = append(gr.edges, edge{From: m, Send: g.Config.Leave, loose: true})
			}
		case g.Config.Enter != "" && (p == nil || m != p.From):
			gr.edges = append(gr.edges, edge{From: m, To: ModeConfig, Send: g.Config.Enter, loose: true})
		}
	}
}

// maxHops bounds a mode change, like scrapli's acquire_priv loop.
func (gr *graph) maxHops() int { return 2*len(gr.edges) + 2 }

func (gr *graph) supports(m Mode) bool {
	if m == ModeConfigSub {
		return slices.ContainsFunc(gr.modes, gr.configuring)
	}
	return m == ModeAny || slices.Contains(gr.modes, m)
}

func (gr *graph) validateModes(cmd Command) error {
	if !gr.supports(cmd.Mode) || !gr.supports(cmd.RequireMode) || !gr.supports(cmd.ExpectMode) {
		return failure.New(failure.CodeUnsupported, "terminal: mode").Because("unknown_mode")
	}
	return nil
}

func (s *Session) checkMode(want Mode) error {
	if !s.c.graph.satisfies(s.mode, want) {
		return failure.New(failure.CodeProtocol, "terminal: mode").Because("unexpected_mode")
	}
	return nil
}

// enter moves the session to a mode that satisfies m, one edge at a time,
// planning again from wherever each edge lands.
func (s *Session) enter(ctx context.Context, m Mode) error {
	gr := s.c.graph
	if m != ModeAny && m != ModeConfigSub && m != modeOperational && !slices.Contains(gr.modes, m) {
		return failure.New(failure.CodeUnsupported, "terminal: mode").Because("unknown_mode")
	}
	for hop := 0; !gr.satisfies(s.mode, m); hop++ {
		if hop >= gr.maxHops() {
			return failure.New(failure.CodeProtocol, "terminal: mode").Because("mode_loop")
		}
		e, ok := gr.next(s.mode, m)
		if !ok {
			if gr.derived && m != ModeConfigSub && !gr.configuring(s.mode) && !gr.configuring(m) {
				// The Privilege/Config fields never promised a way between
				// operational modes they do not name: stay.
				return nil
			}
			return failure.New(failure.CodeUnsupported, "terminal: mode").Because("no_path")
		}
		if err := s.cross(ctx, e); err != nil {
			return err
		}
	}
	return nil
}

// cross takes one edge.
func (s *Session) cross(ctx context.Context, e edge) (err error) {
	if s.o.Observe != nil {
		ev := Event{Kind: ModeStart, From: s.mode, To: e.To}
		s.emit(ctx, ev)
		defer func() {
			ev.Kind, ev.Failure = ModeDone, failure.Primary(err)
			s.emit(ctx, ev)
		}()
	}
	if len(e.pass) > 0 {
		if err := s.authorize(ctx, e); err != nil {
			return err
		}
	} else if err := s.move(ctx, e); err != nil {
		return err
	}
	gr := s.c.graph
	switch {
	case e.loose && gr.configuring(s.mode) == (e.To == ""):
		// Entering configuration left it, or leaving stayed in it.
		return failure.New(failure.CodeProtocol, "terminal: mode")
	case !e.loose && e.To != "" && s.mode != e.To,
		!e.loose && e.To == "" && gr.configuring(s.mode):
		return failure.New(failure.CodeProtocol, "terminal: mode").Because("unexpected_mode")
	}
	return nil
}

func (s *Session) move(ctx context.Context, e edge) error {
	ctx, cancel := context.WithTimeout(ctx, s.o.Timeout)
	defer cancel()
	r, err := s.exchange(ctx, Command{Text: e.Send}, nil)
	if err != nil {
		return err
	}
	if !r.OK() {
		return failure.New(failure.CodeRejected, "terminal: mode").Because(string(r.Reason()))
	}
	for _, line := range r.body {
		if sg, ok := match(e.failed, line); ok {
			return failure.New(failure.CodeRejected, "terminal: mode").Because(string(sg.Reason))
		}
	}
	return nil
}

// authorize takes an edge that may ask for a password, sending the
// credential at most once.
func (s *Session) authorize(ctx context.Context, e edge) error {
	// An explicit disable followed by a new enable starts a separate
	// privilege challenge. Selecting login credentials never renews them.
	var privilegeSent bool
	sent := &privilegeSent
	if e.Secret == SecretPassword || e.Secret == SecretUsername {
		sent = &s.offered[e.Secret]
	}
	cases := s.promptCases()
	for _, re := range e.pass {
		// The password prompt is not output that can report a failure.
		cases = append(cases, expect.Case{Pattern: re, Omit: true, Handler: func(ctx context.Context, x *expect.Session, _ expect.Result) (expect.Action, error) {
			s.emit(ctx, Event{Kind: EnablePrompt, Sensitive: true})
			value := s.creds.value(e.Secret)
			if *sent || value == "" {
				return stop(failure.CodeAuth, ReasonEnableFailed)
			}
			*sent = true
			return sendCredential(ctx, x, value)
		}})
	}
	ctx, cancel := context.WithTimeout(ctx, s.o.Timeout)
	defer cancel()
	bound, err := s.reserveOutput(ctx, 0)
	if err != nil {
		return err
	}
	defer bound.release()
	r, err := s.x.Exchange(ctx, e.Send, cases, append(bound.options(), expect.WithEmptyInput())...)
	if err != nil {
		return s.fail("terminal: enable", err)
	}
	if err := s.arrive(ctx, r); err != nil {
		return s.fail("terminal: enable", err)
	}
	if err := bound.charge(ctx, len(r.Output)); err != nil {
		return err
	}
	for _, line := range render(r.Output) {
		if _, ok := match(e.failed, line); ok {
			return failure.New(failure.CodeAuth, "terminal: enable").Because(string(ReasonEnableFailed))
		}
	}
	if s.mode == e.From {
		return failure.New(failure.CodeAuth, "terminal: enable").Because(string(ReasonEnableFailed))
	}
	return nil
}

// classify returns the mode of a matched prompt: the matching case's mode
// unless that mode excludes the prompt text, then the first other prompt
// that matches and does not exclude it.
func (s *Session) classify(idx int, text string) (Mode, bool) {
	excluded := func(m Mode) bool {
		return slices.ContainsFunc(s.c.graph.specs[m].Exclude, func(x string) bool { return strings.Contains(text, x) })
	}
	if m := s.prompts[idx].mode; !excluded(m) {
		return m, true
	}
	for _, p := range s.prompts {
		if !excluded(p.mode) && p.re.MatchString(text) {
			return p.mode, true
		}
	}
	return ModeAny, false
}
