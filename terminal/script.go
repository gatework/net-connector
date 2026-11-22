package terminal

import (
	"context"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"time"

	"github.com/gatework/netops/failure"
	"github.com/gatework/netops/secret"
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
	// Capture signatures set Vars from their named groups (first match
	// wins); captured values must be safe words.
	Capture []Signature
	Timeout time.Duration
	Idle    time.Duration
	// Continue runs the next step after this one fails on the device's
	// answer. A session failure always stops the script.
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

// Validate checks the script: patterns compile, every placeholder has an
// initial value or an earlier capture, and no step answers a question
// above its allowed risk.
func (sc Script) Validate() error {
	if sc.Name == "" || len(sc.Steps) == 0 {
		return fmt.Errorf("terminal: script needs a name and steps")
	}
	known := map[string]bool{}
	for k := range sc.Vars {
		known[k] = true
	}
	for i, st := range sc.Steps {
		captured, err := st.validate(known)
		if err != nil {
			return fmt.Errorf("terminal: script %s step %d: %w", sc.Name, i+1, err)
		}
		for _, n := range captured {
			known[n] = true
		}
	}
	return nil
}

// validate checks one step against the variables known before it and
// returns the names it captures.
func (st ScriptStep) validate(known map[string]bool) ([]string, error) {
	for _, v := range Placeholders(st.Send) {
		if !known[v] {
			return nil, fmt.Errorf("variable %q is neither set nor captured before", v)
		}
	}
	// Placeholders stand for one safe word each.
	if err := (Command{Text: placeholder.ReplaceAllString(st.Send, "x"), Rules: st.Rules}).Validate(); err != nil {
		return nil, err
	}
	rules, err := compileRules(st.Rules)
	if err != nil {
		return nil, err
	}
	for _, r := range rules {
		if r.Risk > st.Allow {
			return nil, fmt.Errorf("rule %s answers a disruptive question the step does not allow", r.Name)
		}
	}
	for _, set := range [][]Signature{st.Expect, st.Reject} {
		if _, err := compileSigs(set); err != nil {
			return nil, err
		}
	}
	caps, err := compileSigs(st.Capture)
	if err != nil {
		return nil, err
	}
	var names []string
	for _, c := range caps {
		for _, n := range c.re.SubexpNames() {
			if n != "" {
				names = append(names, n)
			}
		}
	}
	return names, nil
}

// RunScript runs sc. It returns the result of every step run and an error
// for the first step that failed without Continue, or for a session
// failure. Failed counts the steps that failed.
func (s *Session) RunScript(ctx context.Context, sc Script) (ScriptResult, error) {
	res := ScriptResult{Name: sc.Name, Vars: maps.Clone(sc.Vars)}
	if err := sc.Validate(); err != nil {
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
	for i, st := range sc.Steps {
		name := st.Name
		if name == "" {
			name = fmt.Sprintf("step%d", i+1)
		}
		text, err := expandVars(st.Send, res.Vars)
		if err != nil {
			return res, failure.Wrap(failure.CodeInvalid, "terminal: script", err)
		}
		cmd := Command{Text: text, Sensitive: st.Sensitive, Rules: st.Rules, Allow: st.Allow, Mode: st.Mode, Timeout: st.Timeout, Idle: st.Idle}
		if err := cmd.Validate(); err != nil {
			return res, failure.Wrap(failure.CodeInvalid, "terminal: script", err)
		}
		sr := StepResult{Name: name, Command: text}
		if st.Sensitive {
			sr.Command = secret.Mask
		}
		if err := s.enter(ctx, st.Mode); err != nil {
			return res, err
		}
		r, err := s.run(ctx, cmd)
		if err != nil {
			sr.Failure, sr.Reason = failure.Primary(err), Reason(failure.Reason(err))
			res.Steps, res.Failed = append(res.Steps, sr), res.Failed+1
			return res, err
		}
		sr.Response = r
		sr.Failure, sr.Reason, sr.Evidence = judge(st, r, res.Vars)
		res.Steps = append(res.Steps, sr)
		if sr.OK() {
			continue
		}
		res.Failed++
		if !st.Continue {
			return res, failure.New(sr.Failure, "terminal: script "+name).Because(string(sr.Reason))
		}
	}
	return res, nil
}

// judge decides the step from the device's answer and takes captures
// into vars. It returns the failure and its reason, or the evidence.
func judge(st ScriptStep, r Response, vars map[string]string) (failure.Code, Reason, Reason) {
	if !r.OK() {
		return failure.CodeRejected, r.Reason(), ""
	}
	body := r.Text()
	reject, _ := compileSigs(st.Reject)
	if sg, ok := match(reject, body); ok {
		return failure.CodeRejected, sg.Reason, ""
	}
	var evidence Reason
	if len(st.Expect) > 0 {
		expect, _ := compileSigs(st.Expect)
		sg, ok := match(expect, body)
		if !ok {
			return failure.CodeUnconfirmed, ReasonNoEvidence, ""
		}
		evidence = sg.Reason
	}
	if len(st.Capture) > 0 {
		caps, _ := compileSigs(st.Capture)
		if !(&captures{values: vars}).take(caps, body) {
			return failure.CodeUnconfirmed, ReasonNoCapture, ""
		}
	}
	return failure.CodeUnset, "", evidence
}
