package terminal

import (
	"context"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"time"

	"github.com/gatework/expect"
	"github.com/gatework/netops/failure"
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

// PlannedCommands validates all steps and resolves the business commands
// known before the first response. Dialogue continuations and commands
// requiring a future capture are not independent static requests.
func (sc Script) PlannedCommands() ([]Command, error) {
	steps, err := sc.compile()
	if err != nil {
		return nil, err
	}
	known := maps.Clone(sc.Vars)
	out := make([]Command, 0, len(steps))
	for i, st := range steps {
		if i == 0 || len(steps[i-1].Until) == 0 {
			if text, err := expandVars(st.Send, known); err == nil {
				out = append(out, Command{Text: text, Sensitive: st.Sensitive, Mode: st.Mode, Allow: st.Allow})
			}
		}
		for _, sig := range st.Capture {
			for _, name := range sig.re.SubexpNames() {
				delete(known, name)
			}
		}
	}
	return out, nil
}

type compiledStep struct {
	ScriptStep
	until []expect.Case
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
		for _, sig := range step.Capture {
			for _, name := range sig.re.SubexpNames() {
				if name != "" {
					// A future capture is a nonempty safe word. Validate
					// its actual value again when running this step.
					known[name] = "x"
				}
			}
		}
	}
	return steps, nil
}

func (st ScriptStep) compile(known map[string]string) (compiledStep, error) {
	text, err := expandVars(st.Send, known)
	if err != nil {
		return compiledStep{}, err
	}
	cmd, err := (Command{Text: text, Allow: st.Allow, Rules: st.Rules, Fail: st.Fail}).compile()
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
	return compiledStep{ScriptStep: st, until: until}, nil
}

// RunScript runs sc. It returns the result of every step run and an error
// for the first step that failed without Continue, or for a session
// failure. Failed counts the steps that failed.
func (s *Session) RunScript(ctx context.Context, sc Script) (ScriptResult, error) {
	res := ScriptResult{Name: sc.Name, Vars: maps.Clone(sc.Vars)}
	steps, err := sc.compile()
	if err != nil {
		return res, failure.Wrap(failure.CodeInvalid, "terminal: script", err)
	}
	if res.Vars == nil {
		res.Vars = map[string]string{}
	}
	release, err := s.acquire()
	if err != nil {
		return res, err
	}
	defer release()
	for i, st := range steps {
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
	text, err := expandVars(st.Send, vars)
	if err != nil {
		return StepResult{}, failure.Wrap(failure.CodeInvalid, "terminal: script", err)
	}
	if err := validateLine(text); err != nil {
		return StepResult{}, failure.Wrap(failure.CodeInvalid, "terminal: script", err)
	}
	cmd := Command{
		Text: text, Sensitive: st.Sensitive, Rules: st.Rules, Allow: st.Allow,
		Mode: st.Mode, Timeout: st.Timeout, Idle: st.Idle, Fail: st.Fail,
	}
	sr := StepResult{Name: name, Command: maskIf(cmd)}
	r, err := s.run(ctx, cmd, st.until...)
	sr.Response = r
	if err != nil {
		sr.Failure, sr.Reason = failure.Primary(err), Reason(failure.Reason(err))
		return sr, err
	}
	sr.Failure, sr.Reason, sr.Evidence = judge(st.ScriptStep, r, vars)
	if sr.OK() && len(st.Until) > 0 {
		if s.question == "" {
			sr.Failure, sr.Reason = failure.CodeUnconfirmed, ReasonNoUntil
		} else if sr.Evidence == "" {
			sr.Evidence = s.question
		}
	}
	if !sr.OK() && (!st.Continue || len(st.until) > 0) {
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

// judge decides the step from the device's answer and takes captures
// into vars. It returns the failure and its reason, or the evidence.
func judge(st ScriptStep, r Response, vars map[string]string) (failure.Code, Reason, Reason) {
	if !r.OK() {
		return failure.CodeRejected, r.Reason(), ""
	}
	body := r.Text()
	if sg, ok := match(st.Reject, body); ok {
		return failure.CodeRejected, sg.Reason, ""
	}
	var evidence Reason
	if len(st.Expect) > 0 {
		evidence, _ = findEvidence(st.Expect, body)
		if evidence == "" {
			return failure.CodeUnconfirmed, ReasonNoEvidence, ""
		}
	}
	if len(st.Capture) > 0 {
		if !(&captures{values: vars}).take(st.Capture, body) {
			return failure.CodeUnconfirmed, ReasonNoCapture, ""
		}
	}
	return failure.CodeUnset, "", evidence
}
