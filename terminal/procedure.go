package terminal

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/gatework/netops/failure"
)

// Procedure is a save, commit, checkpoint or transfer that needs affirmative evidence.
type Procedure struct {
	Name  string
	Steps []Command
	// Success matches the joined bodies of all steps after they complete.
	Success []Signature
	// Failure matches the joined bodies after each step, before accepting it.
	Failure []Signature
	// Evidence checks one response at its zero-based step index. A step with
	// Success signatures must match one before the procedure may advance.
	// When overall Success is empty, the last required step supplies the receipt.
	Evidence map[int]StepEvidence
}

// StepEvidence describes specific signs of success and failure in one step.
// Failure takes precedence over any success or a generic grammar rejection.
type StepEvidence struct {
	Success []Signature
	Failure []Signature
}

// Receipt is the affirmative evidence a Procedure succeeded, with its executed responses.
type Receipt struct {
	Procedure string            `json:"procedure"`
	Evidence  Reason            `json:"evidence"`
	Values    map[string]string `json:"values,omitempty"`
	Responses []Response        `json:"responses"`
}

// Validate checks every step and signature before a procedure sends anything.
func (p Procedure) Validate() error {
	_, err := p.compile()
	return err
}

func (p Procedure) compile() (Procedure, error) {
	fail := func(err error) (Procedure, error) {
		return Procedure{}, fmt.Errorf("terminal: procedure %q: %w", p.Name, err)
	}
	if p.Name == "" || len(p.Steps) == 0 {
		return Procedure{}, fmt.Errorf("terminal: procedure %q needs a name and steps", p.Name)
	}
	var err error
	p.Steps = slices.Clone(p.Steps)
	for i, cmd := range p.Steps {
		if err := cmd.Validate(); err != nil {
			return fail(err)
		}
		if p.Steps[i].Capture, err = compileSigs(cmd.Capture); err != nil {
			return fail(err)
		}
		if p.Steps[i].Rules, err = compileRules(cmd.Rules); err != nil {
			return fail(err)
		}
	}
	signatures, err := (StepEvidence{p.Success, p.Failure}).compile()
	if err != nil {
		return fail(err)
	}
	p.Success, p.Failure = signatures.Success, signatures.Failure
	hasSuccess := len(p.Success) > 0
	if len(p.Evidence) > 0 {
		compiled := make(map[int]StepEvidence, len(p.Evidence))
		for i, step := range p.Evidence {
			if i < 0 || i >= len(p.Steps) {
				return Procedure{}, fmt.Errorf("terminal: procedure %q evidence for missing step %d", p.Name, i)
			}
			if compiled[i], err = step.compile(); err != nil {
				return fail(err)
			}
			hasSuccess = hasSuccess || len(step.Success) > 0
		}
		p.Evidence = compiled
	}
	if !hasSuccess {
		return Procedure{}, fmt.Errorf("terminal: procedure %q needs success evidence", p.Name)
	}
	return p, nil
}

func (e StepEvidence) compile() (StepEvidence, error) {
	var err error
	if e.Success, err = compileSigs(e.Success); err != nil {
		return StepEvidence{}, err
	}
	e.Failure, err = compileSigs(e.Failure)
	return e, err
}

// Execute runs the steps in order and returns a receipt only on affirmative evidence.
// The responses completed before a failure remain available to the caller.
func (s *Session) Execute(ctx context.Context, p Procedure) (Receipt, error) {
	p, err := p.compile()
	if err != nil {
		return Receipt{}, failure.Wrap(failure.CodeInvalid, "terminal: procedure", err)
	}
	release, err := s.acquire()
	if err != nil {
		return Receipt{}, err
	}
	defer release()
	rec := Receipt{Procedure: p.Name}
	var all strings.Builder
	hasLines := false
	var evidence Reason
	var values map[string]string
	caps, err := newCaptures(p.Steps)
	if err != nil {
		return rec, err
	}
	for i, cmd := range p.Steps {
		if cmd.Text, err = caps.expand(cmd.Text); err != nil {
			return rec, failure.Wrap(failure.CodeInvalid, "terminal: "+p.Name, err)
		}
		r, err := s.runInMode(ctx, cmd)
		if err != nil {
			return rec, err
		}
		rec.Responses = append(rec.Responses, r)
		// Preserve the public cross-step contract, including empty body lines.
		// Procedures with only step evidence never build or rescan a transcript.
		if len(p.Success)+len(p.Failure) > 0 {
			appendLines(&all, &hasLines, r.Body)
			if sig, ok := match(p.Failure, all.String()); ok {
				return rec, failure.New(failure.CodeRejected, "terminal: "+p.Name).Because(string(sig.Reason))
			}
		}
		step := p.Evidence[i]
		if err := p.checkResponse(step, r); err != nil {
			return rec, err
		}
		if len(cmd.Capture) > 0 && !caps.take(cmd.Capture, r.Text()) {
			return rec, failure.New(failure.CodeUnconfirmed, "terminal: "+p.Name).Because(string(ReasonNoCapture))
		}
		if len(step.Success) > 0 {
			evidence, values = findEvidence(step.Success, r.Text())
			if evidence == "" {
				return rec, p.unconfirmed()
			}
		}
	}
	if len(p.Success) > 0 {
		evidence, values = findEvidence(p.Success, all.String())
		if evidence == "" {
			return rec, p.unconfirmed()
		}
	}
	rec.Evidence, rec.Values = evidence, maps.Clone(caps.values)
	maps.Copy(rec.Values, values)
	return rec, nil
}

func (p Procedure) checkResponse(step StepEvidence, r Response) error {
	if len(step.Failure) > 0 {
		if sig, ok := match(step.Failure, r.Text()); ok {
			return failure.New(failure.CodeRejected, "terminal: "+p.Name).Because(string(sig.Reason))
		}
	}
	if !r.OK() {
		return failure.New(failure.CodeRejected, "terminal: "+p.Name).Because(string(r.Reason()))
	}
	return nil
}

func (p Procedure) unconfirmed() error {
	return failure.New(failure.CodeUnconfirmed, "terminal: "+p.Name).Because(string(ReasonNoEvidence))
}

func findEvidence(signatures []Signature, text string) (Reason, map[string]string) {
	for _, sig := range signatures {
		m := sig.re.FindStringSubmatch(text)
		if m == nil {
			continue
		}
		var values map[string]string
		for i, name := range sig.re.SubexpNames() {
			if name != "" && m[i] != "" {
				if values == nil {
					values = make(map[string]string)
				}
				values[name] = m[i]
			}
		}
		return sig.Reason, values
	}
	return "", nil
}

// appendLines preserves empty lines across consecutive procedure responses.
func appendLines(out *strings.Builder, hasLines *bool, lines []string) {
	for _, line := range lines {
		if *hasLines {
			out.WriteByte('\n')
		}
		out.WriteString(line)
		*hasLines = true
	}
}
