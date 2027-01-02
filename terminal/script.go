package terminal

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/gatework/expect"
	"github.com/gatework/netops/v2/failure"
)

// Script is an operator-defined dialogue: commands sent in order, each
// with the questions it may answer, the evidence it must show and the
// values it captures for later steps. Every step runs through the same
// engine as Run: pagers, errors, unknown questions and risk apply.
type Script struct {
	Name string
	// Vars are the initial values of "{{.name}}" placeholders.
	Vars  map[string]string
	Steps []ScriptStep
}

// ScriptStep is one command of a Script.
type ScriptStep struct {
	Name string
	// Send is the command; "{{.name}}" placeholders take Vars and earlier
	// captures.
	Send string
	// Sensitive masks the command in results and events.
	Sensitive bool
	Mode      Mode
	// Rules answer this step's questions, before the grammar's.
	Rules []Rule
	// Allow is the highest risk the step may answer.
	Allow Risk
	// Expect, when set, must match the step's body: one signature is
	// enough. Reject signatures fail the step.
	Expect []Signature
	Reject []Signature
	// Fail are line signatures that reject the step, in addition to the
	// grammar's Errors.
	Fail []Signature
	// Until, when set, ends the step when the received text ends in a
	// matching signature for a multi-part dialogue ("Destination
	// filename?"): the next step continues the dialogue and must not
	// change mode. A script cannot end inside a dialogue.
	Until []Signature
	// Capture signatures set Vars from their named groups (first match
	// wins); captured values must be safe words.
	Capture []Signature
	Timeout time.Duration
	Idle    time.Duration
	// MaxOutput tightens the response byte limit for this step only.
	// Zero inherits the session and request limits.
	MaxOutput int64
	// Continue runs the next step after this one fails on the device's
	// answer. A session failure or a failed Until step always stops the
	// script, since the next step would be an answer, not a command.
	Continue bool
}

// StepResult is what one step did.
type StepResult struct {
	Name     string   `json:"name"`
	Command  string   `json:"command"`
	Response Response `json:"response"`
	// Evidence is the Expect signature that matched.
	Evidence Reason `json:"evidence,omitempty"`
	// Failure and Reason are set when the step failed.
	Failure failure.Code `json:"failure,omitempty"`
	Reason  Reason       `json:"reason,omitempty"`
}

// OK reports whether the step succeeded.
func (r StepResult) OK() bool { return r.Failure == failure.CodeUnset }

// ScriptResult is what a Script did.
type ScriptResult struct {
	Name   string            `json:"name"`
	Steps  []StepResult      `json:"steps"`
	Vars   map[string]string `json:"vars,omitempty"`
	Failed int               `json:"failed"`
}

var placeholder = regexp.MustCompile(`\{\{\s*\.([A-Za-z_][A-Za-z0-9_]*)\s*\}\}`)

// Placeholders returns the variable names text uses.
func Placeholders(text string) []string {
	var out []string
	for _, m := range placeholder.FindAllStringSubmatch(text, -1) {
		if !slices.Contains(out, m[1]) {
			out = append(out, m[1])
		}
	}
	return out
}

func expandVars(text string, vars map[string]string) (string, error) {
	var missing string
	out := placeholder.ReplaceAllStringFunc(text, func(m string) string {
		name := placeholder.FindStringSubmatch(m)[1]
		v, ok := vars[name]
		if !ok && missing == "" {
			missing = name
		}
		return v
	})
	if missing != "" {
		return "", fmt.Errorf("terminal: variable %q has no value", missing)
	}
	return out, nil
}

// Clone returns an independent copy of the variables, steps and their rules.
func (sc Script) Clone() Script {
	sc.Vars = maps.Clone(sc.Vars)
	sc.Steps = slices.Clone(sc.Steps)
	for i := range sc.Steps {
		step := &sc.Steps[i]
		step.Rules = slices.Clone(step.Rules)
		step.Expect = slices.Clone(step.Expect)
		step.Reject = slices.Clone(step.Reject)
		step.Fail = slices.Clone(step.Fail)
		step.Until = slices.Clone(step.Until)
		step.Capture = slices.Clone(step.Capture)
	}
	return sc
}

// Validate checks the script: patterns compile, every placeholder has an
// initial value or an earlier capture, and no step answers a question
// above its allowed risk.
func (sc Script) Validate() error {
	_, err := sc.compile()
	return err
}

// ScriptPlan is an immutable compiled dialogue. Each run gets its own
// variables, capture bindings and step results. Its zero value is invalid.
type ScriptPlan struct {
	name  string
	vars  map[string]string
	steps []compiledStep
}

// String keeps script variables, commands and replies out of logs.
func (ScriptPlan) String() string { return "terminal.ScriptPlan" }

// GoString also hides the plan when printed in Go syntax.
func (p ScriptPlan) GoString() string { return p.String() }

// Compile validates the entire dialogue and binds commands that do not
// depend on device output. Answers belong to the preceding question.
func (sc Script) Compile() (ScriptPlan, error) {
	steps, err := sc.compile()
	if err != nil {
		return ScriptPlan{}, err
	}
	known := maps.Clone(sc.Vars)
	for i := range steps {
		st := &steps[i]
		if i == 0 || len(steps[i-1].until) == 0 {
			// A missing variable here can only be a future capture. The
			// syntactic pass has already checked every placeholder.
			st.static, _ = expandVars(st.Send, known)
		}
		forgetOutputs(known, st.Capture)
	}
	return ScriptPlan{name: sc.Name, vars: maps.Clone(sc.Vars), steps: steps}, nil
}

// Checks returns masked, statically known business commands in source order.
// Dynamic commands are checked after their captures become available.
func (p ScriptPlan) Checks() []CommandCheck {
	checks := make([]CommandCheck, 0, len(p.steps))
	for i, st := range p.steps {
		if st.static != "" {
			checks = append(checks, st.command(st.static).preview(i+1))
		}
	}
	return checks
}

// ValidateCommands passes private copies of known commands, including
// sensitive text, to a trusted validator. Use Checks for external policy.
func (p ScriptPlan) ValidateCommands(validate func(Command) error) error {
	if len(p.steps) == 0 || validate == nil {
		return failure.New(failure.CodeInvalid, "terminal: script")
	}
	for _, st := range p.steps {
		if st.static != "" {
			if err := validate(st.command(st.static).Clone()); err != nil {
				return err
			}
		}
	}
	return nil
}

type compiledStep struct {
	ScriptStep
	until  []expect.Case
	static string
}

func (st ScriptStep) command(text string) Command {
	return Command{
		Text: text, Sensitive: st.Sensitive, Rules: st.Rules, Allow: st.Allow,
		Mode: st.Mode, Timeout: st.Timeout, Idle: st.Idle, MaxOutput: st.MaxOutput, Fail: st.Fail,
	}
}

// Compile every pattern before sending the first command, including those
// used by later dialogue steps. Execution reuses these immutable matchers.
func (sc Script) compile() ([]compiledStep, error) {
	if sc.Name == "" || len(sc.Steps) == 0 {
		return nil, fmt.Errorf("terminal: script needs a name and steps")
	}
	known := make(map[string]string, len(sc.Vars))
	maps.Copy(known, sc.Vars)
	steps := make([]compiledStep, len(sc.Steps))
	for i, st := range sc.Steps {
		step, err := st.compile(known)
		if err == nil && len(st.Until) > 0 {
			switch {
			case i == len(sc.Steps)-1:
				err = fmt.Errorf("until on the last step leaves the dialogue open")
			case sc.Steps[i+1].Mode != ModeAny:
				err = fmt.Errorf("the step after an until step continues the dialogue and cannot change mode")
			}
		}
		if err != nil {
			return nil, fmt.Errorf("terminal: script %s step %d: %w", sc.Name, i+1, err)
		}
		steps[i] = step
		for name := range captureNames(step.Capture) {
			// A future capture is a nonempty safe word. Its actual
			// value must still be validated during execution.
			known[name] = "x"
		}
	}
	return steps, nil
}

func (st ScriptStep) compile(known map[string]string) (compiledStep, error) {
	if st.Sensitive && len(st.Capture) > 0 {
		return compiledStep{}, fmt.Errorf("sensitive step cannot export captures")
	}
	text, err := expandVars(st.Send, known)
	if err != nil {
		return compiledStep{}, err
	}
	cmd, err := st.command(text).compile()
	if err != nil {
		return compiledStep{}, err
	}
	st.Rules, st.Fail = cmd.Rules, cmd.Fail
	for _, r := range st.Rules {
		if r.Risk > st.Allow {
			return compiledStep{}, fmt.Errorf("rule %s answers a disruptive question the step does not allow", r.Name)
		}
	}
	checks, err := (StepEvidence{Success: st.Expect, Failure: st.Reject}).compile()
	if err != nil {
		return compiledStep{}, err
	}
	st.Expect, st.Reject = checks.Success, checks.Failure
	if st.Capture, err = compileCaptures(st.Capture); err != nil {
		return compiledStep{}, err
	}
	until := make([]expect.Case, len(st.Until))
	for i, sig := range st.Until {
		if sig.Reason == "" {
			return compiledStep{}, fmt.Errorf("until signature has no reason")
		}
		p, err := questionPattern(sig.Pattern)
		if err != nil {
			return compiledStep{}, fmt.Errorf("until signature %s: %w", sig.Reason, err)
		}
		until[i] = expect.Case{Name: string(sig.Reason), Pattern: p}
	}
	st.Until = slices.Clone(st.Until)
	return compiledStep{ScriptStep: st, until: until}, nil
}

// RunScript runs sc. It returns the result of every step run and an error
// for the first step that failed without Continue, or for a session
// failure. Failed counts the steps that failed.
func (s *Session) RunScript(ctx context.Context, sc Script) (ScriptResult, error) {
	plan, err := sc.Compile()
	if err != nil {
		return ScriptResult{Name: sc.Name}, failure.Wrap(failure.CodeInvalid, "terminal: script", err)
	}
	return s.RunScriptPlan(ctx, plan)
}

// ValidateScriptPlan checks all declared modes without I/O, including those
// on steps whose command text depends on runtime captures.
func (s *Session) ValidateScriptPlan(plan ScriptPlan) error {
	if len(plan.steps) == 0 {
		return failure.New(failure.CodeInvalid, "terminal: script")
	}
	for i := range plan.steps {
		if !s.c.graph.supports(plan.steps[i].Mode) {
			return failure.New(failure.CodeUnsupported, "terminal: mode").Because("unknown_mode")
		}
	}
	return nil
}

// RunScriptPlan executes a previously compiled dialogue. The caller may
// reuse the plan concurrently on other sessions.
func (s *Session) RunScriptPlan(ctx context.Context, plan ScriptPlan) (ScriptResult, error) {
	res := ScriptResult{Name: plan.name, Vars: maps.Clone(plan.vars)}
	if err := s.ValidateScriptPlan(plan); err != nil {
		return res, err
	}
	if res.Vars == nil {
		res.Vars = map[string]string{}
	}
	release, err := s.acquire()
	if err != nil {
		return res, err
	}
	defer release()
	defer func() { s.scriptStep = 0 }()
	for i := range plan.steps {
		if err := s.protectReplies(plan.steps[i].Rules); err != nil {
			return res, err
		}
	}
	for i, st := range plan.steps {
		s.scriptStep = i + 1
		sr, err := s.step(ctx, i, st, res.Vars)
		if sr.Name != "" {
			res.Steps = append(res.Steps, sr)
		}
		if !sr.OK() {
			res.Failed++
		}
		if err != nil {
			return res, s.hangUp(ctx, err)
		}
	}
	return res, nil
}

// step runs one script step. It returns an error for a session failure,
// or for a failed step that the script must not continue past.
func (s *Session) step(ctx context.Context, i int, st compiledStep, vars map[string]string) (StepResult, error) {
	name := st.Name
	if name == "" {
		name = fmt.Sprintf("step%d", i+1)
	}
	sr := StepResult{Name: name}
	text, err := expandVars(st.Send, vars)
	forgetOutputs(vars, st.Capture)
	if err != nil {
		sr.Failure, sr.Reason = failure.CodeUnconfirmed, ReasonNoCapture
		return sr, failure.New(sr.Failure, "terminal: script").Because(string(sr.Reason))
	}
	if err := validateLine(text); err != nil {
		sr.Failure = failure.CodeInvalid
		return sr, failure.Wrap(sr.Failure, "terminal: script", err)
	}
	cmd := st.command(text)
	sr.Command = maskIf(cmd)
	if s.question == "" && s.o.ValidateCommand != nil {
		if err := s.o.ValidateCommand(ctx, cmd.Clone()); err != nil {
			sr.Failure, sr.Reason = failure.Primary(err), Reason(failure.Reason(err))
			return sr, err
		}
	}
	r, err := s.run(ctx, cmd, st.until...)
	sr.Response = r.Response
	if err != nil {
		sr.Failure, sr.Reason = failure.Primary(err), Reason(failure.Reason(err))
		return sr, err
	}
	decision := judge(st.ScriptStep, r.Response, s.evidence(strings.Join(r.body, "\n")), s.question)
	sr.Failure, sr.Reason, sr.Evidence = decision.failure, decision.reason, decision.evidence
	if sr.OK() {
		maps.Copy(vars, decision.captures)
	} else if !st.Continue || len(st.until) > 0 {
		// Never send the next answer as an independent command at a prompt.
		return sr, failure.New(sr.Failure, "terminal: script "+name).Because(string(sr.Reason))
	}
	return sr, nil
}

// hangUp ends an open dialogue before returning err: it aborts and waits
// for the prompt, or breaks the session.
func (s *Session) hangUp(ctx context.Context, err error) error {
	if s.question == "" {
		return err
	}
	return s.resync(ctx, err)
}

type stepDecision struct {
	failure  failure.Code
	reason   Reason
	evidence Reason
	captures map[string]string
}

// judge evaluates the entire reply before the caller publishes any captures.
func judge(st ScriptStep, r Response, body evidenceText, question Reason) stepDecision {
	if !r.OK() {
		return stepDecision{failure: failure.CodeRejected, reason: r.Reason()}
	}
	if sg, ok := match(st.Reject, body.text); ok {
		return stepDecision{failure: failure.CodeRejected, reason: sg.Reason}
	}
	var evidence Reason
	if len(st.Expect) > 0 {
		evidence = body.expect(st.Expect)
		if evidence == "" {
			return stepDecision{failure: failure.CodeUnconfirmed, reason: ReasonNoEvidence}
		}
	}
	var values map[string]string
	if len(st.Capture) > 0 {
		values = body.capture(st.Capture)
		if len(values) == 0 {
			return stepDecision{failure: failure.CodeUnconfirmed, reason: ReasonNoCapture}
		}
	}
	if len(st.Until) > 0 {
		if question == "" {
			return stepDecision{failure: failure.CodeUnconfirmed, reason: ReasonNoUntil, evidence: evidence}
		}
		evidence = cmp.Or(evidence, question)
	}
	return stepDecision{evidence: evidence, captures: values}
}
