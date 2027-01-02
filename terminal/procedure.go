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
	_, err := p.Compile()
	return err
}

// ProcedurePlan is a compiled, immutable procedure. It can be shared by
// concurrent sessions. Its zero value is invalid.
type ProcedurePlan struct {
	procedure    Procedure
	names        map[string]bool
	lastRequired int
	sensitive    bool
}

// Compile detaches every rule and signature from the caller. Mode support
// belongs to the target session and is checked separately before dispatch.
func (p Procedure) Compile() (ProcedurePlan, error) {
	p, err := p.compile()
	if err != nil {
		return ProcedurePlan{}, err
	}
	outputs := newCaptures(p.Steps)
	if err := outputs.validateOrder(p.Steps); err != nil {
		return ProcedurePlan{}, fmt.Errorf("terminal: procedure %q: %w", p.Name, err)
	}
	return ProcedurePlan{
		procedure:    p,
		names:        outputs.names,
		lastRequired: p.lastRequiredStep(),
		sensitive:    slices.ContainsFunc(p.Steps, func(c Command) bool { return c.Sensitive }),
	}, nil
}

// Checks returns independent, masked previews in source order. A command
// that depends on a capture retains its placeholders until dispatch.
func (plan ProcedurePlan) Checks() []CommandCheck {
	checks := make([]CommandCheck, len(plan.procedure.Steps))
	for i, cmd := range plan.procedure.Steps {
		checks[i] = cmd.preview(i + 1)
	}
	return checks
}

// String keeps procedure commands and replies out of logs.
func (ProcedurePlan) String() string { return "terminal.ProcedurePlan" }

// GoString also hides the plan when printed in Go syntax.
func (plan ProcedurePlan) GoString() string { return plan.String() }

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
	signatures, err := (StepEvidence{p.Success, p.Failure}).compile(true)
	if err != nil {
		return fail(err)
	}
	p.Success, p.Failure = signatures.Success, signatures.Failure
	hasSuccess := len(p.Success) > 0
	if p.Evidence != nil {
		compiled := make(map[int]StepEvidence, len(p.Evidence))
		for i, step := range p.Evidence {
			if i < 0 || i >= len(p.Steps) {
				return Procedure{}, fmt.Errorf("terminal: procedure %q evidence for missing step %d", p.Name, i)
			}
			if compiled[i], err = step.compile(true); err != nil {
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

func (e StepEvidence) compile(procedureSuccess bool) (StepEvidence, error) {
	var err error
	if e.Success, err = compileSignatures(e.Success, procedureSuccess); err != nil {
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

// ValidateProcedurePlan checks all declared modes without acquiring the
// session, invoking policies or performing any I/O.
func (s *Session) ValidateProcedurePlan(plan ProcedurePlan) error {
	if len(plan.procedure.Steps) == 0 {
		return failure.New(failure.CodeInvalid, "terminal: procedure")
	}
	for _, cmd := range plan.procedure.Steps {
		if err := s.c.graph.validateModes(cmd); err != nil {
			return err
		}
	}
	return nil
}

// Execute compiles and runs a procedure. A later cleanup failure preserves
// the affirmative receipt. An unanswered command is included only if its
// own write entered the transport.
func (s *Session) Execute(ctx context.Context, p Procedure) (Receipt, error) {
	plan, err := p.Compile()
	if err != nil {
		return Receipt{}, failure.Wrap(failure.CodeInvalid, "terminal: procedure", err)
	}
	return s.ExecutePlan(ctx, plan)
}

// ExecutePlan runs an immutable plan with fresh capture bindings, receipts
// and deadlines. Each dispatch still checks the live mode and send guard.
func (s *Session) ExecutePlan(ctx context.Context, plan ProcedurePlan) (Receipt, error) {
	if err := s.ValidateProcedurePlan(plan); err != nil {
		return Receipt{}, err
	}
	release, err := s.acquire()
	if err != nil {
		return Receipt{}, err
	}
	defer release()
	for i := range plan.procedure.Steps {
		if err := s.protectReplies(plan.procedure.Steps[i].Rules); err != nil {
			return Receipt{}, err
		}
	}
	run := procedureRun{
		plan:    &plan,
		caps:    captures{names: plan.names, values: make(map[string]string)},
		receipt: Receipt{Procedure: plan.procedure.Name},
	}
	err = run.execute(ctx, s)
	// A later cleanup failure can coexist with an affirmative receipt.
	// Cross-step groups cannot be attributed to individual sensitive lines.
	if run.receipt.Evidence != "" && !plan.sensitive {
		run.receipt.Values = run.caps.values
		maps.Copy(run.receipt.Values, run.values)
	}
	return run.receipt, err
}

// A run owns its mutable state. A transcript is built only when the
// declaration requires evidence spanning more than one response.
type procedureRun struct {
	plan     *ProcedurePlan
	caps     captures
	receipt  Receipt
	values   map[string]string
	all      strings.Builder
	hasLines bool
}

func (run *procedureRun) execute(ctx context.Context, s *Session) error {
	p := run.plan.procedure
	var landingErr error
	for i, cmd := range p.Steps {
		text, err := run.caps.expand(cmd.Text)
		if err != nil {
			return failure.Wrap(failure.CodeUnconfirmed, "terminal: "+p.Name, err).Because(string(ReasonNoCapture))
		}
		cmd.Text = text
		forgetOutputs(run.caps.values, cmd.Capture)
		r, err := s.run(ctx, cmd)
		if err == nil || r.Verdict == Unanswered {
			run.receipt.Responses = append(run.receipt.Responses, r.Response)
		}
		if err != nil {
			return err
		}
		if err := run.observe(s, i, r); err != nil {
			return err
		}
		// Keep existing proof if the mode changed, but never navigate
		// back into a new candidate to execute a subsequent step.
		if landingErr = s.checkMode(cmd.ExpectMode); landingErr != nil && i != len(p.Steps)-1 {
			return landingErr
		}
	}
	if len(p.Success) > 0 {
		reason, values := s.evidence(run.all.String()).success(p.Success)
		if reason == "" {
			if landingErr != nil {
				return landingErr
			}
			return p.unconfirmed()
		}
		rs := run.receipt.Responses
		run.confirm(reason, values, rs[0].Started, rs[len(rs)-1])
	}
	return landingErr
}

func (run *procedureRun) observe(s *Session, i int, r commandResult) error {
	p := run.plan.procedure
	if len(p.Success)+len(p.Failure) > 0 {
		appendLines(&run.all, &run.hasLines, r.body)
		if sig, ok := match(p.Failure, run.all.String()); ok {
			return failure.New(failure.CodeRejected, "terminal: "+p.Name).Because(string(sig.Reason))
		}
	}
	step := p.Evidence[i]
	var body evidenceText
	if len(step.Success)+len(step.Failure)+len(p.Steps[i].Capture) > 0 {
		body = s.evidence(strings.Join(r.body, "\n"))
	}
	if err := p.checkResponse(step, r.Response, body.text); err != nil {
		return err
	}
	if sigs := p.Steps[i].Capture; len(sigs) > 0 && !run.caps.take(sigs, body) {
		return failure.New(failure.CodeUnconfirmed, "terminal: "+p.Name).Because(string(ReasonNoCapture))
	}
	if len(step.Success) > 0 {
		reason, values := body.success(step.Success)
		if reason == "" {
			return p.unconfirmed()
		}
		if i == run.plan.lastRequired {
			run.confirm(reason, values, r.Started, r.Response)
		}
	}
	return nil
}

func (run *procedureRun) confirm(reason Reason, values map[string]string, started time.Time, last Response) {
	run.receipt.Evidence = reason
	run.receipt.SentAt = started
	run.receipt.AcknowledgedAt = last.Started.Add(last.Duration)
	run.values = values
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

func (p Procedure) checkResponse(step StepEvidence, r Response, body string) error {
	if len(step.Failure) > 0 {
		if sig, ok := match(step.Failure, body); ok {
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
