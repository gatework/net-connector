package terminal

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/gatework/netops/v2/failure"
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
	// SentAt and AcknowledgedAt bound the local observation of Evidence.
	// For a cross-step signature the interval starts with the first step.
	SentAt         time.Time `json:"sent_at,omitzero"`
	AcknowledgedAt time.Time `json:"acknowledged_at,omitzero"`
	// Deadline is the conservative rollback deadline for a confirmed commit.
	Deadline time.Time `json:"deadline,omitzero"`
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
		if p.Steps[i], err = cmd.compile(); err != nil {
			return fail(err)
		}
		if cmd.Sensitive && len(cmd.Capture) > 0 {
			return fail(fmt.Errorf("sensitive step cannot export captures"))
		}
		if p.Steps[i].Capture, err = compileCaptures(cmd.Capture); err != nil {
			return fail(err)
		}
	}
	if err := validateCaptureOrder(p.Steps); err != nil {
		return fail(err)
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
	for _, sig := range e.Success {
		if sig.re.MatchString("") {
			return StepEvidence{}, fmt.Errorf("terminal: success signature %s matches empty input", sig.Reason)
		}
	}
	e.Failure, err = compileSigs(e.Failure)
	return e, err
}

func (p Procedure) prepare(gr *graph) (Procedure, error) {
	p, err := p.compile()
	if err != nil {
		return Procedure{}, failure.Wrap(failure.CodeInvalid, "terminal: procedure", err)
	}
	for _, cmd := range p.Steps {
		if err := gr.validateModes(cmd); err != nil {
			return Procedure{}, err
		}
	}
	return p, nil
}

// Execute runs the steps in order and returns a receipt only on affirmative evidence.
// A later cleanup failure preserves the affirmative receipt. An unanswered
// command is included only if its own write entered the transport.
func (s *Session) Execute(ctx context.Context, p Procedure) (rec Receipt, err error) {
	p, err = p.prepare(s.c.graph)
	if err != nil {
		return Receipt{}, err
	}
	release, err := s.acquire()
	if err != nil {
		return Receipt{}, err
	}
	defer release()
	rec.Procedure = p.Name
	var all strings.Builder
	hasLines := false
	var landingErr error
	var evidence Reason
	var values map[string]string
	caps := newCaptures(p.Steps)
	lastRequired := p.lastRequiredStep()
	defer func() {
		rec.publishValues(p, caps.values, values)
	}()
	for i, cmd := range p.Steps {
		if cmd.Text, err = caps.expand(cmd.Text); err != nil {
			return rec, failure.Wrap(failure.CodeUnconfirmed, "terminal: "+p.Name, err).Because(string(ReasonNoCapture))
		}
		forgetOutputs(caps.values, cmd.Capture)
		r, err := s.run(ctx, cmd)
		if err == nil || r.Verdict == Unanswered {
			rec.Responses = append(rec.Responses, cmd.project(r))
		}
		if err != nil {
			return rec, err
		}
		// Preserve the public cross-step contract, including empty body lines.
		// Procedures with only step evidence never build or rescan a transcript.
		if len(p.Success)+len(p.Failure) > 0 {
			appendLines(&all, &hasLines, r.Body)
			if sig, ok := match(p.Failure, all.String()); ok {
				return rec, failure.New(failure.CodeRejected, "terminal: "+p.Name).Because(string(sig.Reason))
			}
		}
		reason, captured, err := p.checkStep(i, r, caps)
		if err != nil {
			return rec, err
		}
		if i == lastRequired {
			rec.Evidence, rec.SentAt, rec.AcknowledgedAt = reason, r.Started, r.Started.Add(r.Duration)
			values = captured
		}
		// Keep the already observed positive proof even when the mode
		// changed. No later step may silently open another candidate.
		if landingErr = s.checkMode(cmd.ExpectMode); landingErr != nil && i != len(p.Steps)-1 {
			return rec, landingErr
		}
	}
	if len(p.Success) > 0 {
		evidence, values = findEvidence(p.Success, all.String())
		if evidence == "" {
			if landingErr != nil {
				return rec, landingErr
			}
			return rec, p.unconfirmed()
		}
		last := rec.Responses[len(rec.Responses)-1]
		rec.Evidence, rec.SentAt, rec.AcknowledgedAt = evidence, rec.Responses[0].Started, last.Started.Add(last.Duration)
	}
	return rec, landingErr
}

// Cross-step success requires the complete transcript. Otherwise the
// last step with a required success signature establishes the proof.
func (p Procedure) lastRequiredStep() int {
	last := -1
	if len(p.Success) == 0 {
		for i, step := range p.Evidence {
			if len(step.Success) > 0 {
				last = max(last, i)
			}
		}
	}
	return last
}

func (p Procedure) checkStep(i int, r Response, caps *captures) (Reason, map[string]string, error) {
	step := p.Evidence[i]
	if err := p.checkResponse(step, r); err != nil {
		return "", nil, err
	}
	if sigs := p.Steps[i].Capture; len(sigs) > 0 && !caps.take(sigs, r.Text()) {
		return "", nil, failure.New(failure.CodeUnconfirmed, "terminal: "+p.Name).Because(string(ReasonNoCapture))
	}
	if len(step.Success) == 0 {
		return "", nil, nil
	}
	reason, values := findEvidence(step.Success, r.Text())
	if reason == "" {
		return "", nil, p.unconfirmed()
	}
	return reason, values, nil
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
		if len(m) == 0 || m[0] == "" {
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

// Captured values from a cross-step signature cannot be attributed to
// individual steps. Keep them private if any contributing step was sensitive.
func (r *Receipt) publishValues(p Procedure, captured, values map[string]string) {
	if r.Evidence == "" || slices.ContainsFunc(p.Steps, func(cmd Command) bool { return cmd.Sensitive }) {
		return
	}
	r.Values = maps.Clone(captured)
	maps.Copy(r.Values, values)
}
