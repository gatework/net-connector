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
	// Until, when set, ends the step at the first matching signature
	// instead of at a prompt, for multi-part dialogues ("Destination
	// filename?"): the next step continues the dialogue and must not
	// change mode. A script cannot end inside a dialogue.
	Until []Signature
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
		if err == nil && len(st.Until) > 0 {
			switch {
			case i == len(sc.Steps)-1:
				err = fmt.Errorf("until on the last step leaves the dialogue open")
			case sc.Steps[i+1].Mode != ModeAny:
				err = fmt.Errorf("the step after an until step continues the dialogue and cannot change mode")
			}
		}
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
	for _, set := range [][]Signature{st.Expect, st.Reject, st.Fail, st.Until} {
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
func (s *Session) step(ctx context.Context, i int, st ScriptStep, vars map[string]string) (StepResult, error) {
	name := st.Name
	if name == "" {
		name = fmt.Sprintf("step%d", i+1)
	}
	text, err := expandVars(st.Send, vars)
	if err != nil {
		return StepResult{}, failure.Wrap(failure.CodeInvalid, "terminal: script", err)
	}
	cmd := Command{Text: text, Sensitive: st.Sensitive, Rules: st.Rules, Allow: st.Allow, Mode: st.Mode, Timeout: st.Timeout, Idle: st.Idle, Fail: st.Fail}
	if err := cmd.Validate(); err != nil {
		return StepResult{}, failure.Wrap(failure.CodeInvalid, "terminal: script", err)
	}
	sr := StepResult{Name: name, Command: maskIf(cmd)}
	if err := s.enter(ctx, st.Mode); err != nil {
		return StepResult{}, err
	}
	var r Response
	if len(st.Until) > 0 {
		r, err = s.dialogue(ctx, cmd, st.Until)
	} else {
		r, err = s.run(ctx, cmd)
		s.talking = s.talking && err != nil
	}
	if err != nil {
		sr.Failure, sr.Reason = failure.Primary(err), Reason(failure.Reason(err))
		return sr, err
	}
	sr.Response = r
	sr.Failure, sr.Reason, sr.Evidence = judge(st, r, vars)
	if sr.OK() && len(st.Until) > 0 {
		if !s.talking {
			sr.Failure, sr.Reason = failure.CodeUnconfirmed, ReasonNoUntil
		} else if sr.Evidence == "" && len(r.Notices) > 0 {
			sr.Evidence = r.Notices[len(r.Notices)-1].Reason // the until signature
		}
	}
	if !sr.OK() && (!st.Continue || s.talking) {
		// A failed step inside a dialogue cannot be continued safely.
		return sr, failure.New(sr.Failure, "terminal: script "+name).Because(string(sr.Reason))
	}
	return sr, nil
}

// hangUp ends an open dialogue before returning err: it aborts and waits
// for the prompt, or breaks the session.
func (s *Session) hangUp(ctx context.Context, err error) error {
	if !s.talking {
		return err
	}
	s.talking = false
	return s.resync(ctx, err)
}

// dialogue sends cmd and waits for one of until, or for a prompt (the
// dialogue did not happen). An until match leaves the session talking.
func (s *Session) dialogue(ctx context.Context, cmd Command, until []Signature) (Response, error) {
	if s.o.Guard != nil {
		if err := s.o.Guard(ctx, cmd); err != nil {
			return Response{}, err
		}
	}
	sigs, err := compileSigs(until)
	if err != nil {
		return Response{}, failure.Wrap(failure.CodeInvalid, "terminal: script", err)
	}
	start := s.o.Now()
	cases := make([]expect.Case, 0, len(sigs)+len(s.prompts)+1)
	for _, sg := range sigs {
		cases = append(cases, expect.Case{Pattern: pattern(sg.re)})
	}
	n := len(cases)
	cases = append(cases, s.promptCases()...)
	cases = append(cases, expect.Case{Pattern: expect.EOF(), Handler: func(context.Context, *expect.Session, expect.Result) (expect.Action, error) {
		return stop(failure.CodeClosed, "")
	}})
	if _, err := s.x.SendLine(ctx, cmd.Text); err != nil {
		return Response{}, s.fail("terminal: send", err)
	}
	r, err := s.x.Expect(ctx, cases, expect.WithTimeout(cmp(cmd.Timeout, s.o.Timeout)), expect.WithOutputLimit(s.o.MaxOutput))
	if err != nil {
		return Response{}, s.failed(ctx, err)
	}
	var resp Response
	if r.CaseIndex < n {
		s.talking = true
		resp = s.response(cmd, r.Output, "")
		resp.Prompt, resp.Mode = "", s.mode
		resp.Issues = append(resp.Issues, Issue{Reason: sigs[r.CaseIndex].Reason, Line: len(resp.Body)})
		if resp.Verdict == Accepted {
			// The until signature is evidence, not a rejection.
			resp.Issues = resp.Issues[:len(resp.Issues)-1]
			resp.Notices = append(resp.Notices, Issue{Reason: sigs[r.CaseIndex].Reason, Line: len(resp.Body)})
		}
	} else {
		r.CaseIndex -= n
		if err := s.arrive(r); err != nil {
			s.broken = true
			return Response{}, err
		}
		s.talking = false
		resp = s.response(cmd, r.Output, r.Match)
	}
	resp.Duration = s.o.Now().Sub(start)
	if s.o.Observe != nil {
		s.o.Observe(Event{Command: maskIf(cmd), Mode: s.mode, Verdict: resp.Verdict, Reason: resp.Reason(), Bytes: len(resp.Raw), Duration: resp.Duration})
	}
	return resp, nil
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
