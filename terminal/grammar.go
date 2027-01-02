package terminal

import (
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/gatework/expect"
	"github.com/gatework/netops/v2/failure"
)

// Mode is the CLI mode a prompt indicates. The well-known modes below
// cover most CLIs; a grammar may name others (Grammar.Modes, Edges).
type Mode string

// Well-known CLI modes. ModeAny on a Command means the command runs in
// whatever mode the session is in; ModeConfigSub asks for any
// configuration mode, so a command stays in the view it is in.
const (
	ModeAny        Mode = ""
	ModeUser       Mode = "user"       // Cisco ">", Comware "<host>"
	ModePrivileged Mode = "privileged" // Cisco "#"
	ModeConfig     Mode = "config"     // Cisco "(config)#", Comware "[host]", Junos "#"
	ModeConfigSub  Mode = "config_sub" // interface and other sub-views
)

func (m Mode) String() string {
	if m == ModeAny {
		return "any"
	}
	return string(m)
}

// Configuring reports whether m is one of the well-known configuration
// modes. A session's grammar may declare others; see
// Session.ModeConfiguring.
func (m Mode) Configuring() bool { return m == ModeConfig || m == ModeConfigSub }

// Risk grades what answering a question does.
type Risk uint8

// Risk levels.
const (
	// RiskRoutine answers are expected in normal operation: paging,
	// overwriting the startup file during a save, accepting a default file
	// name.
	RiskRoutine Risk = iota
	// RiskDisruptive answers interrupt service or lose data: reboot, reset
	// saved configuration, delete, erase, rollback.
	RiskDisruptive
)

// Reason is a stable, safe-to-report name of a device utterance, such as
// "invalid_input" or "save_ok". It never contains device output.
type Reason string

// Common reasons. Vendor grammars may define more.
const (
	ReasonInvalidInput  Reason = "invalid_input"
	ReasonIncomplete    Reason = "incomplete_command"
	ReasonAmbiguous     Reason = "ambiguous_command"
	ReasonWrongParam    Reason = "wrong_parameter"
	ReasonNotFound      Reason = "not_found"
	ReasonPermission    Reason = "permission_denied"
	ReasonBusy          Reason = "device_busy"
	ReasonCommandFailed Reason = "command_failed"
	ReasonLoginFailed   Reason = "login_failed"
	ReasonLocked        Reason = "account_locked"
	ReasonExpired       Reason = "password_expired"
	ReasonEnableFailed  Reason = "enable_failed"
	ReasonWarning       Reason = "warning"
	ReasonAsync         Reason = "async_log"
	ReasonUnanswered    Reason = "unanswered_question"
	ReasonDisruptive    Reason = "disruptive_question"
	ReasonStalled       Reason = "stalled"
	ReasonNoEvidence    Reason = "no_success_evidence"
	ReasonNilStream     Reason = "nil_stream"
	ReasonDesynced      Reason = "desynced"
	ReasonNoCapture     Reason = "capture_missing"
	ReasonNoUntil       Reason = "until_not_seen"
)

// Signature is one recognizable device utterance. Pattern is a Go regular
// expression matched against single response lines (for Errors, Warnings
// and Async) or against the whole response (for Procedure evidence).
type Signature struct {
	Reason  Reason
	Pattern string
	// ConsistentLines opts a procedure success signature into whole-line
	// matching. All such signatures with the same reason must yield the
	// same named values across the response, or success is unconfirmed.
	ConsistentLines bool `json:",omitempty"`
	re              *regexp.Regexp
}

// Sig declares a signature.
func Sig(reason Reason, pattern string) Signature { return Signature{Reason: reason, Pattern: pattern} }

// Host is the placeholder for the hostname in a Prompt expression.
const Host = "{host}"

// hostClass is what a hostname may contain before the session learns it.
const hostClass = `[^\s<>\[\]#()$%@]+`

// Prompt recognizes the prompt of one mode. Expr is a regular expression
// in which Host stands for the hostname (platforms whose prompt shows no
// hostname, such as Radware's ">> Main#", omit it); it may also define the groups
// "role" (HA state such as "active" or "M") and "pending" (uncommitted
// marker such as VRP's "*"). The expression matches the whole last line.
type Prompt struct {
	Mode Mode
	Expr string
}

func (p Prompt) compile(host string) (expect.Pattern, error) {
	return streamPattern(p.expression(host), host != "")
}
func (p Prompt) expression(host string) string {
	h := `(?P<host>` + hostClass + `)`
	if host != "" {
		h = `(?P<host>` + regexp.QuoteMeta(host) + `)`
	}
	return lineBoundary + `[\x00 \t]*(?:` + strings.ReplaceAll(p.Expr, Host, h) + `)[ \t]*$`
}

// Login is the authentication dialogue.
type Login struct {
	// Banner rules answer pre-login screens such as "Press RETURN".
	Banner []Rule
	// Username and Password match in-band credential prompts (Telnet, or
	// AAA asking again after SSH authentication).
	Username []string
	Password []string
	// Failed and Locked recognize a refused login.
	Failed []Signature
	Locked []Signature
	// Expired answers forced password-change questions, normally "N".
	Expired []Rule
	// Timeout bounds the whole login; zero means 30s.
	Timeout time.Duration
}

// Privilege is the escalation dialogue, such as Cisco "enable".
type Privilege struct {
	Command  string
	From     Mode // the mode that needs escalation, normally ModeUser
	Password []string
	Failed   []Signature
}

// ConfigMode enters and leaves configuration mode.
type ConfigMode struct {
	Enter string // "configure terminal", "system-view", "configure private"
	Leave string // "end", "return", "exit"
}

// Grammar is a device dialect. It is plain data: vendors compose it from
// shared fragments and Validate compiles it.
type Grammar struct {
	// LineEnding terminates sent lines; empty means "\n".
	LineEnding string
	// Width is the terminal width requested from the transport; 0 means 511.
	Width       int
	Login       Login
	Prompts     []Prompt
	Privilege   *Privilege
	Config      ConfigMode
	Preparation []string
	// EchoSync makes each command wait for its own echo before matching
	// prompts and questions (expect WithEcho), the strongest guard against
	// answers drifting one command behind. Enable it only for a platform
	// whose echo is verified on real devices: a device that redraws a long
	// command differently fails the command at its timeout. Without it,
	// input pending before a command is discarded.
	EchoSync bool
	// Pager rules answer "--More--" and similar when paging cannot be
	// disabled. Their text is removed from responses.
	Pager []Rule
	// Errors are response lines that mean the command was rejected.
	Errors []Signature
	// Warnings are response lines kept as notices.
	Warnings []Signature
	// Async are asynchronous log lines removed from responses.
	Async []string
	// Questions are generic question shapes. Text at the end of the stream
	// that matches one and no Rule is an unanticipated question.
	Questions []string
	// Rules answer known confirmations.
	Rules []Rule
	// Abort is sent to cancel an unanswered question; empty means Ctrl-C.
	Abort string
	// Logout ends the CLI session from the user or privileged mode
	// ("quit", "exit", "logout"), so the device frees its VTY line at once
	// instead of at its idle timeout. Empty means the stream is just
	// closed.
	Logout string
	// Modes declare configuring modes and prompt exclusions; Edges are the
	// ways between modes and Default the mode a login ends in. Without
	// Edges, the graph is derived from Privilege and Config: escalation
	// from Privilege.From, Config.Enter into ModeConfig, Config.Leave out
	// of configuration, Default privileged when Privilege is set.
	Modes   []ModeSpec
	Edges   []Edge
	Default Mode
	// Redact are regular expressions whose submatches (or whole matches)
	// are masked in session transcripts, for secrets the device prints in
	// configuration ("password cipher (\S+)"). Results keep the raw text.
	Redact []string
}

// Clone returns a grammar whose rules and mode graph can be edited independently.
func (g Grammar) Clone() Grammar {
	g.Login.Banner = slices.Clone(g.Login.Banner)
	g.Login.Username = slices.Clone(g.Login.Username)
	g.Login.Password = slices.Clone(g.Login.Password)
	g.Login.Failed = slices.Clone(g.Login.Failed)
	g.Login.Locked = slices.Clone(g.Login.Locked)
	g.Login.Expired = slices.Clone(g.Login.Expired)
	g.Prompts = slices.Clone(g.Prompts)
	if g.Privilege != nil {
		p := *g.Privilege
		p.Password, p.Failed = slices.Clone(p.Password), slices.Clone(p.Failed)
		g.Privilege = &p
	}
	g.Preparation = slices.Clone(g.Preparation)
	g.Pager = slices.Clone(g.Pager)
	g.Errors = slices.Clone(g.Errors)
	g.Warnings = slices.Clone(g.Warnings)
	g.Async = slices.Clone(g.Async)
	g.Questions = slices.Clone(g.Questions)
	g.Rules = slices.Clone(g.Rules)
	g.Redact = slices.Clone(g.Redact)
	g.Modes = slices.Clone(g.Modes)
	for i := range g.Modes {
		g.Modes[i].Exclude = slices.Clone(g.Modes[i].Exclude)
	}
	g.Edges = slices.Clone(g.Edges)
	for i := range g.Edges {
		e := &g.Edges[i]
		e.Password, e.Failed = slices.Clone(e.Password), slices.Clone(e.Failed)
	}
	return g
}

// compiled is a validated Grammar.
type compiled struct {
	g         Grammar
	errors    []Signature
	warnings  []Signature
	async     []*regexp.Regexp
	questions []expect.Pattern
	user      []expect.Pattern
	pass      []expect.Pattern
	redact    []*regexp.Regexp
	graph     *graph
}

// Validate checks and compiles the grammar.
func (g Grammar) Validate() error {
	_, err := g.compile()
	return err
}

// RecordedResponse classifies an already decoded command body using the same
// rejection, warning and asynchronous message rules as a live response. A
// remaining pager marker means the capture cannot establish completeness.
// MaxOutput counts the supplied bytes and one LF between lines, before
// filtering. An absent echo or prompt contributes no bytes.
func (g Grammar) RecordedResponse(cmd Command, body []string) (Response, error) {
	cmd, err := cmd.compile()
	if err != nil {
		return Response{}, err
	}
	c, err := g.compile()
	if err != nil {
		return Response{}, err
	}
	if cmd.MaxOutput > 0 {
		// Subtract from the limit to avoid overflowing int on repeated lines.
		remaining := cmd.MaxOutput - int64(max(0, len(body)-1))
		for _, line := range body {
			if int64(len(line)) > remaining {
				return Response{}, outputLimit()
			}
			remaining -= int64(len(line))
		}
	}
	for _, pager := range g.Pager {
		// A decoded marker occupies its own line. Configuration descriptions
		// and banners can contain the same words.
		re, err := regexp.Compile(`^[ \t]*(?:` + pager.Pattern + `)` + tail)
		if err != nil {
			return Response{}, err
		}
		if slices.ContainsFunc(body, re.MatchString) {
			return Response{}, failure.New(failure.CodeIncomplete, "terminal: recorded pager")
		}
	}
	return cmd.project(c.classifyBody(cmd, Response{Command: cmd.Text}, slices.Clone(body))), nil
}

// validateActions checks commands sent without calling Session.Run.
func (g Grammar) validateActions() error {
	for _, line := range g.Preparation {
		if err := validateLine(line); err != nil {
			return fmt.Errorf("terminal: preparation: %w", err)
		}
	}
	for _, line := range []string{g.Config.Enter, g.Config.Leave, g.Logout} {
		if line == "" {
			continue
		}
		if err := validateLine(line); err != nil {
			return fmt.Errorf("terminal: mode change or logout: %w", err)
		}
	}
	return nil
}

func (g Grammar) compile() (*compiled, error) {
	if g.Login.Timeout < 0 {
		return nil, fmt.Errorf("terminal: negative login timeout")
	}
	if len(g.Prompts) == 0 {
		return nil, fmt.Errorf("terminal: grammar has no prompts")
	}
	if err := g.validateActions(); err != nil {
		return nil, err
	}
	for _, p := range g.Prompts {
		if _, err := p.compile(""); err != nil {
			return nil, fmt.Errorf("terminal: prompt %q: %w", p.Expr, err)
		}
	}
	c := &compiled{g: g}
	var err error
	if c.errors, err = compileSigs(g.Errors); err != nil {
		return nil, err
	}
	if c.warnings, err = compileSigs(g.Warnings); err != nil {
		return nil, err
	}
	c.g.Login.Failed, err = compileSigs(g.Login.Failed)
	if err != nil {
		return nil, err
	}
	c.g.Login.Locked, err = compileSigs(g.Login.Locked)
	if err != nil {
		return nil, err
	}
	if c.async, err = compileAll(g.Async); err != nil {
		return nil, err
	}
	if c.redact, err = compileAll(g.Redact); err != nil {
		return nil, err
	}
	for _, set := range []struct {
		in  []string
		out *[]expect.Pattern
	}{{g.Questions, &c.questions}, {g.Login.Username, &c.user}, {g.Login.Password, &c.pass}} {
		if *set.out, err = compileStreamPatterns(set.in); err != nil {
			return nil, err
		}
	}
	if c.graph, err = compileGraph(g); err != nil {
		return nil, err
	}
	for _, set := range []struct {
		rules *[]Rule
		scope ruleScope
	}{
		{&c.g.Pager, pagerRule},
		{&c.g.Rules, grammarRule},
		{&c.g.Login.Banner, loginRule},
		{&c.g.Login.Expired, loginRule},
	} {
		if *set.rules, err = compileRules(*set.rules, set.scope); err != nil {
			return nil, err
		}
	}
	return c, nil
}

// tail anchors a question pattern at the end of the received text: a
// question is only a question while the device waits on it.
const tail = `[ \t]*$`

func compileAll(exprs []string) ([]*regexp.Regexp, error) {
	out := make([]*regexp.Regexp, len(exprs))
	for i, e := range exprs {
		re, err := regexp.Compile(e)
		if err != nil {
			return nil, fmt.Errorf("terminal: pattern %q: %w", e, err)
		}
		out[i] = re
	}
	return out, nil
}

func compileSigs(in []Signature) ([]Signature, error) {
	return compileSignatures(in, false)
}

func compileSignatures(in []Signature, procedureSuccess bool) ([]Signature, error) {
	out := slices.Clone(in)
	for i := range out {
		if out[i].Reason == "" {
			return nil, fmt.Errorf("terminal: signature %q has no reason", out[i].Pattern)
		}
		pattern := out[i].Pattern
		if out[i].ConsistentLines {
			if !procedureSuccess {
				return nil, fmt.Errorf("terminal: signature %s requires procedure success evidence", out[i].Reason)
			}
			pattern = `\A(?:` + pattern + `)\z`
		}
		re, err := regexp.Compile(pattern)
		if err != nil {
			return nil, fmt.Errorf("terminal: signature %s: %w", out[i].Reason, err)
		}
		out[i].re = re
	}
	return out, nil
}

// matchAny returns the first signature of sets, in order, matching s.
func matchAny(s string, sets ...[]Signature) (Signature, bool) {
	for _, set := range sets {
		if sg, ok := match(set, s); ok {
			return sg, true
		}
	}
	return Signature{}, false
}

// match returns the first signature whose pattern matches s.
func match(sigs []Signature, s string) (Signature, bool) {
	for _, sg := range sigs {
		if sg.re.MatchString(s) {
			return sg, true
		}
	}
	return Signature{}, false
}

func anyMatch(res []*regexp.Regexp, s string) bool {
	return slices.ContainsFunc(res, func(re *regexp.Regexp) bool { return re.MatchString(s) })
}

const lineBoundary = `(?:^|[\r\n])`

func compileStreamPatterns(exprs []string) ([]expect.Pattern, error) {
	out := make([]expect.Pattern, len(exprs))
	for i, expr := range exprs {
		p, err := questionPattern(expr)
		if err != nil {
			return nil, err
		}
		out[i] = p
	}
	return out, nil
}

// Group the entire expression so the end anchor applies to every alternative
// and a local multiline flag cannot turn it into an end-of-line match.
func questionPattern(expr string) (expect.Pattern, error) {
	prefilter := strings.HasPrefix(strings.TrimPrefix(expr, "(?i)"), lineBoundary)
	return streamPattern("(?:"+expr+")"+tail, prefilter)
}

// streamPattern retains the original match span, including a leading newline.
// For a prompt or pager with our standard line boundary, a zero-width LF
// anchor lets expect resume its candidate search on the last unfinished line.
// The original pattern supplies the exact start once a candidate is found.
// Conjunctions omit captures, so hostname discovery uses the original alone.
func streamPattern(expr string, prefilter bool) (expect.Pattern, error) {
	exact, err := expect.Compile(expr)
	if err != nil || !prefilter {
		return exact, err
	}
	// Prompt and question expressions both end at the input boundary.
	candidate, err := expect.Compile(strings.Replace(expr, lineBoundary, `(?:(?m:^)|\r)`, 1))
	if err != nil {
		return expect.Pattern{}, err
	}
	return expect.All(candidate, exact), nil
}
