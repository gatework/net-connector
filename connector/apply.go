package connector

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/gatework/net-connector/driver"
	"github.com/gatework/net-connector/terminal"
	"github.com/gatework/netops/v2/change"
	"github.com/gatework/netops/v2/failure"
)

// OnError is what Apply does when the device rejects a line.
type OnError uint8

// Error policies.
const (
	// StopOnError sends nothing after the first rejected line and leaves
	// what was applied in place.
	StopOnError OnError = iota
	// ContinueOnError sends every line and reports each rejection.
	ContinueOnError
	// RollbackOnError stops at the first rejected line and restores the
	// checkpoint taken before the first line. It needs a platform that
	// declares checkpoints and ConfigSet.Checkpoint.
	RollbackOnError
)

// ConfigSet is a block of configuration lines for one device.
type ConfigSet struct {
	Lines   []change.Command
	OnError OnError
	// Save persists the configuration after every line was accepted, on
	// platforms that save (candidate platforms persist on commit).
	Save bool
	// Checkpoint names a checkpoint to take before the first line.
	Checkpoint string
	// Commit configures private candidate platforms. Shared candidates require CommitShared.
	Commit driver.CommitOptions
}

// LineResult is the device's verdict on one line.
type LineResult struct {
	terminal.WriteReceipt
	Line int `json:"line"` // 1-based within the requested lines
	// Command is the line, masked when sensitive.
	Command string           `json:"command"`
	Verdict terminal.Verdict `json:"verdict"`
	Reason  terminal.Reason  `json:"reason,omitempty"`
	Failure failure.Code     `json:"failure,omitempty"`
}

// ApplyReport is what Apply did.
type ApplyReport struct {
	// Procedure summaries retain evidence even if a later stage fails.
	CheckpointStage *StageResult `json:"checkpoint_stage,omitempty"`
	RollbackStage   *StageResult `json:"rollback_stage,omitempty"`
	SaveStage       *StageResult `json:"save_stage,omitempty"`
	CommitStage     *StageResult `json:"commit_stage,omitempty"`

	// Lines are the lines sent, in order; lines after a stop are absent.
	// Candidate platforms report no lines: the commit is atomic.
	Lines      []LineResult `json:"lines,omitempty"`
	Rejected   int          `json:"rejected"`
	Checkpoint string       `json:"checkpoint,omitempty"`
	// Commit retains the procedure receipt even when the device did not confirm it.
	Commit *terminal.Receipt `json:"commit,omitempty"`
	// Deadline, when set, is when a commit made with Commit.Confirm rolls
	// back unless Session.ConfirmCommit confirms it.
	Deadline   time.Time `json:"deadline,omitzero"`
	Saved      bool      `json:"saved"`
	RolledBack bool      `json:"rolled_back"`
}

// Accepted counts affirmative per-line verdicts. A lost reply is never an acknowledgement.
func (r ApplyReport) Accepted() int {
	n := 0
	for _, line := range r.Lines {
		if line.Verdict == terminal.Accepted && line.Failure == failure.CodeUnset {
			n++
		}
	}
	return n
}

// Unanswered reports a command whose write entered the transport without a device verdict.
func (r ApplyReport) Unanswered() bool {
	for _, stage := range r.stages() {
		if stage != nil && stage.Unanswered {
			return true
		}
	}
	if r.Commit != nil && slices.ContainsFunc(r.Commit.Responses, func(x terminal.Response) bool { return x.Verdict == terminal.Unanswered }) {
		return true
	}
	return slices.ContainsFunc(r.Lines, func(l LineResult) bool { return l.Verdict == terminal.Unanswered })
}

// NeedsReview reports uncertain writes, missing proof or a pending commit.
// Always inspect the returned error and individual results for known failures.
func (r ApplyReport) NeedsReview() bool {
	if r.Unanswered() || !r.Deadline.IsZero() {
		return true
	}
	for _, stage := range r.stages() {
		if stage != nil && stage.NeedsReview() {
			return true
		}
	}
	return false
}

func (r ApplyReport) stages() [4]*StageResult {
	return [4]*StageResult{r.CheckpointStage, r.SaveStage, r.RollbackStage, r.CommitStage}
}

// Apply validates the entire block before taking a checkpoint or sending
// configuration. Candidate platforms load and commit the block atomically.
// Other platforms enter configuration mode once, record each verdict,
// follow the error policy, leave configuration mode and optionally save.
// The first rejection is reported as CodeRejected even if cleanup fails.
// A session failure or leaving configuration mode before the last line
// stops the operation immediately, even with ContinueOnError.
func (s *Session) Apply(ctx context.Context, set ConfigSet) (result ApplyReport, err error) {
	// Keep the validated batch stable across hooks and checkpoint creation.
	set.Lines = slices.Clone(set.Lines)
	ctx, done, err := s.acquireOp(ctx, &operation{kind: OpApply, save: set.Save}, false)
	if err != nil {
		return ApplyReport{}, err
	}
	defer func() { done(err) }()

	plan, err := s.prepareApply(ctx, set)
	if err != nil {
		return ApplyReport{}, err
	}
	if plan.commit != nil {
		rec, err := s.commitPlan(ctx, plan.commit, set.Commit)
		// Apply owns the receipt handoff. Only the child counts its commands.
		op := current(ctx)
		op.attempted = len(rec.Responses) != 0
		op.confirmed, op.pending = rec.Evidence != "", !rec.Deadline.IsZero()
		return candidateReport(rec, err), err
	}
	return s.applyRunning(ctx, plan)
}

type applyPlan struct {
	runningPlan

	set    ConfigSet
	commit *procedurePlan
}

// Both PreflightApply and Apply check this exact plan before any mutation.
// A nil procedure denotes a platform with a running configuration.
func (s *Session) prepareApply(ctx context.Context, set ConfigSet) (applyPlan, error) {
	current(ctx).write = true
	if err := s.allowed(ctx, true); err != nil {
		return applyPlan{}, err
	}
	cm, commits := driver.As[driver.Committer](s.drv)
	if err := s.validateSet(set, commits); err != nil {
		return applyPlan{}, err
	}
	plan := applyPlan{set: set}
	if commits {
		p, err := s.buildCommit(cm, set)
		if err != nil {
			return applyPlan{}, err
		}
		// Detach any driver-owned slices before even the outer policy runs.
		compiled, err := s.compileProcedure(p)
		if err != nil {
			return applyPlan{}, err
		}
		if err := s.plan(ctx, commandList{lines: set.Lines}); err != nil {
			return applyPlan{}, err
		}
		plan.commit, err = s.reviewProcedure(ctx, OpCommit, compiled, true)
		return plan, err
	}
	if err := s.plan(ctx, set.runningLines()); err != nil {
		return applyPlan{}, err
	}
	var err error
	plan.runningPlan, err = s.planExtras(ctx, set.Checkpoint, set.Save)
	if err == nil && set.OnError == RollbackOnError {
		plan.rollback, err = s.planCheckpoint(ctx, OpRollback, set.Checkpoint)
	}
	return plan, err
}

func (s *Session) validateSet(set ConfigSet, commits bool) error {
	if len(set.Lines) == 0 {
		return failure.New(failure.CodeInvalid, "connector: apply").Because("empty")
	}
	if set.OnError > RollbackOnError || set.Commit.Confirm < 0 {
		return failure.New(failure.CodeInvalid, "connector: apply").Because("invalid_options")
	}

	if set.OnError == RollbackOnError && (commits || set.Checkpoint == "" || !s.CanCheckpoint()) {
		return failure.New(failure.CodeUnsupported, "connector: apply").Because("rollback_needs_checkpoint")
	}
	if !commits {
		if s.candidatePlatform {
			return candidateControl()
		}
		if set.Commit != (driver.CommitOptions{}) {
			return failure.New(failure.CodeUnsupported, "connector: apply").Because("commit_options")
		}
		return nil
	}
	if set.Checkpoint != "" {
		return failure.New(failure.CodeUnsupported, "connector: apply").Because("candidate_checkpoint")
	}
	if set.OnError == ContinueOnError {
		return failure.New(failure.CodeUnsupported, "connector: apply").Because("candidate_is_atomic")
	}
	return s.checkCommitOptions(set.Commit)
}

func (s *Session) buildCommit(cm driver.Committer, set ConfigSet) (terminal.Procedure, error) {
	body := make([]string, len(set.Lines))
	for i, l := range set.Lines {
		if l.Sensitive {
			return terminal.Procedure{}, failure.New(failure.CodeUnsupported, "connector: apply").Because("sensitive_commit")
		}
		body[i] = l.Text
	}
	if err := s.checkCommitBody(body); err != nil {
		return terminal.Procedure{}, err
	}
	p, err := cm.CommitProcedure(body, set.Commit)
	if err != nil {
		return terminal.Procedure{}, failure.Wrap(failure.CodeInvalid, "connector: commit", err)
	}
	return p, nil
}

func (s *Session) applyRunning(ctx context.Context, plan applyPlan) (ApplyReport, error) {
	set := plan.set
	var rep ApplyReport
	if plan.checkpoint != nil {
		stage, err := s.executeStage(ctx, plan.checkpoint)
		rep.CheckpointStage = &stage
		if err != nil {
			return rep, err
		}
		rep.Checkpoint = set.Checkpoint
	}
	first, err := s.applyLines(ctx, set, &rep)
	err = s.leave(ctx, err)
	if first != "" {
		if err == nil && plan.rollback != nil {
			var stage StageResult
			stage, err = s.executeStage(ctx, plan.rollback)
			rep.RollbackStage = &stage
			rep.RolledBack = stage.Status == StageConfirmed
		}
		return rep, errors.Join(rejectedBecause(first), err)
	}
	if err != nil {
		return rep, err
	}
	if plan.save != nil {
		stage, err := s.executeStage(ctx, plan.save)
		rep.SaveStage = &stage
		rep.Saved = stage.Status == StageConfirmed
		return rep, err
	}
	return rep, nil
}

func (set ConfigSet) runningLines() commandList {
	return commandList{lines: set.Lines, mode: terminal.ModeConfigSub}
}

// applyLines sends the lines in configuration mode. It returns the reason
// of the first rejection, and an error only for session failures.
func (s *Session) applyLines(ctx context.Context, set ConfigSet, rep *ApplyReport) (terminal.Reason, error) {
	var first terminal.Reason
	for i, cmd := range set.runningLines().all() {
		r, err := s.t.Run(ctx, cmd)
		rep.Lines = appendLine(rep.Lines, i, set.Lines[i].Display(), r, err)
		if err != nil {
			return first, err
		}
		if r.OK() {
			continue
		}
		rep.Rejected++
		if first == "" {
			first = r.Reason()
		}
		if set.OnError != ContinueOnError {
			break
		}
	}
	return first, nil
}

func appendLine(lines []LineResult, index int, display string, r terminal.Response, err error) []LineResult {
	if r.Command == "" {
		return lines
	}
	return append(lines, LineResult{WriteReceipt: r.WriteReceipt, Line: index + 1, Command: display,
		Verdict: r.Verdict, Reason: r.Reason(), Failure: failure.Primary(err)})
}

func candidateReport(rec terminal.Receipt, err error) ApplyReport {
	var rep ApplyReport
	if rec.Procedure != "" {
		rep.Commit = &rec
	}
	stage := stageOf(rec, err)
	rep.CommitStage = &stage
	rep.Saved = stage.Status == StageConfirmed || stage.Status == StagePending
	rep.Deadline = rec.Deadline
	return rep
}

func rejectedBecause(r terminal.Reason) error {
	return failure.New(failure.CodeRejected, "connector: apply").Because(string(r))
}
