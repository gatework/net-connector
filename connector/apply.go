package connector

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/gatework/net-connector/driver"
	"github.com/gatework/net-connector/terminal"
	"github.com/gatework/netops/change"
	"github.com/gatework/netops/failure"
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
	// Commit configures candidate platforms (Junos, PAN-OS).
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
	if r.Commit != nil && slices.ContainsFunc(r.Commit.Responses, func(x terminal.Response) bool { return x.Verdict == terminal.Unanswered }) {
		return true
	}
	return slices.ContainsFunc(r.Lines, func(l LineResult) bool { return l.Verdict == terminal.Unanswered })
}

// Apply validates the entire block before taking a checkpoint or sending
// configuration. Candidate platforms load and commit the block atomically.
// Other platforms enter configuration mode once, record each verdict,
// follow the error policy, leave configuration mode and optionally save.
// The first rejection is reported as CodeRejected even if cleanup fails.
// A session failure stops the operation immediately.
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
		rec, err := s.runCommit(ctx, *plan.commit, set.Commit)
		current(ctx).confirmed, current(ctx).pending = rec.Evidence != "", !rec.Deadline.IsZero()
		return candidateReport(rec, err), err
	}
	return s.applyRunning(ctx, set)
}

type applyPlan struct{ commit *terminal.Procedure }

// Both PreflightApply and Apply check this exact plan before any mutation.
// A nil procedure denotes a platform with a running configuration.
func (s *Session) prepareApply(ctx context.Context, set ConfigSet) (applyPlan, error) {
	current(ctx).write = true
	if err := s.allowed(ctx, true); err != nil {
		return applyPlan{}, err
	}
	plan, err := s.validateSet(set)
	if err != nil {
		return applyPlan{}, err
	}
	mode := terminal.ModeAny
	if plan.commit == nil {
		mode = terminal.ModeConfigSub
	}
	if err := s.plan(ctx, changeLines(set.Lines, mode)); err != nil {
		return applyPlan{}, err
	}
	if plan.commit != nil {
		return plan, s.planProcedure(ctx, OpCommit, *plan.commit, true)
	}
	if err := s.planExtras(ctx, set.Checkpoint, set.Save); err != nil {
		return applyPlan{}, err
	}
	if set.OnError == RollbackOnError {
		cp, _ := driver.As[driver.Checkpointer](s.drv)
		rollback, err := cp.RollbackProcedure(set.Checkpoint)
		if err != nil {
			return applyPlan{}, failure.Wrap(failure.CodeInvalid, "connector: rollback", err)
		}
		return applyPlan{}, s.planProcedure(ctx, OpRollback, rollback, true)
	}
	return applyPlan{}, nil
}

func (s *Session) validateSet(set ConfigSet) (applyPlan, error) {
	if len(set.Lines) == 0 {
		return applyPlan{}, failure.New(failure.CodeInvalid, "connector: apply").Because("empty")
	}
	if set.OnError > RollbackOnError || set.Commit.Confirm < 0 {
		return applyPlan{}, failure.New(failure.CodeInvalid, "connector: apply").Because("invalid_options")
	}
	cm, commits := driver.As[driver.Committer](s.drv)
	if set.OnError == RollbackOnError && (commits || set.Checkpoint == "" || !s.CanCheckpoint()) {
		return applyPlan{}, failure.New(failure.CodeUnsupported, "connector: apply").Because("rollback_needs_checkpoint")
	}
	if !commits {
		if set.Commit != (driver.CommitOptions{}) {
			return applyPlan{}, failure.New(failure.CodeUnsupported, "connector: apply").Because("commit_options")
		}
		return applyPlan{}, nil
	}
	if set.Checkpoint != "" {
		return applyPlan{}, failure.New(failure.CodeUnsupported, "connector: apply").Because("candidate_checkpoint")
	}
	if set.OnError == ContinueOnError {
		return applyPlan{}, failure.New(failure.CodeUnsupported, "connector: apply").Because("candidate_is_atomic")
	}
	if err := s.checkCommitOptions(set.Commit); err != nil {
		return applyPlan{}, err
	}
	body := make([]string, len(set.Lines))
	for i, l := range set.Lines {
		if l.Sensitive {
			return applyPlan{}, failure.New(failure.CodeUnsupported, "connector: apply").Because("sensitive_commit")
		}
		body[i] = l.Text
	}
	p, err := cm.CommitProcedure(body, set.Commit)
	if err != nil {
		return applyPlan{}, failure.Wrap(failure.CodeInvalid, "connector: commit", err)
	}
	return applyPlan{commit: &p}, nil
}

func (s *Session) applyRunning(ctx context.Context, set ConfigSet) (ApplyReport, error) {
	var rep ApplyReport
	if set.Checkpoint != "" {
		if err := s.checkpoint(ctx, OpCheckpoint, set.Checkpoint, driver.Checkpointer.CheckpointProcedure); err != nil {
			return rep, err
		}
		rep.Checkpoint = set.Checkpoint
	}
	first, err := s.applyLines(ctx, set, &rep)
	err = s.leave(ctx, err)
	if first != "" {
		if err == nil && set.OnError == RollbackOnError {
			err = s.checkpoint(ctx, OpRollback, set.Checkpoint, driver.Checkpointer.RollbackProcedure)
			rep.RolledBack = err == nil
		}
		return rep, errors.Join(rejectedBecause(first), err)
	}
	if err != nil {
		return rep, err
	}
	if set.Save {
		if err := s.save(ctx); err != nil {
			return rep, err
		}
		rep.Saved = true
	}
	return rep, nil
}

// applyLines sends the lines in configuration mode. It returns the reason
// of the first rejection, and an error only for session failures.
func (s *Session) applyLines(ctx context.Context, set ConfigSet, rep *ApplyReport) (terminal.Reason, error) {
	var first terminal.Reason
	for i, l := range set.Lines {
		// ModeConfigSub accepts any configuration view, so a line that
		// enters an interface view keeps the next line there.
		r, err := s.t.Run(ctx, terminal.Command{Text: l.Text, Sensitive: l.Sensitive, Mode: terminal.ModeConfigSub})
		rep.Lines = appendLine(rep.Lines, i, l.Display(), r, err)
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
	if err != nil && r.Verdict != terminal.Unanswered {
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
	rep.Saved = err == nil || rec.Evidence == "commit_ok" || rec.Evidence == "commit_pending"
	rep.Deadline = rec.Deadline
	return rep
}

func rejectedBecause(r terminal.Reason) error {
	return failure.New(failure.CodeRejected, "connector: apply").Because(string(r))
}

// RunScript runs an interactive script. A step with a configurable reply,
// a continued dialogue or a template whose final command is unknown needs
// a writable session, as does any step the platform classifies as a change.
func (s *Session) RunScript(ctx context.Context, sc terminal.Script) (result terminal.ScriptResult, err error) {
	if s.instrumented() {
		sc = sc.Clone()
	}
	ctx, done, err := s.acquire(ctx, OpScript, false)
	if err != nil {
		return terminal.ScriptResult{}, err
	}
	defer func() { done(err) }()

	write := slices.ContainsFunc(sc.Steps, func(st terminal.ScriptStep) bool {
		return len(st.Until) > 0 || len(terminal.Placeholders(st.Send)) > 0 ||
			s.changesCommand(terminal.Command{Text: st.Send, Mode: st.Mode, Rules: st.Rules, Allow: st.Allow})
	})
	if err := s.allowed(ctx, write); err != nil {
		return terminal.ScriptResult{}, err
	}
	var cmds []terminal.Command
	if len(s.life.policies) > 0 {
		cmds, err = sc.PlannedCommands()
		if err != nil {
			return terminal.ScriptResult{}, failure.Wrap(failure.CodeInvalid, "connector: script", err)
		}
	}
	res := terminal.ScriptResult{Name: sc.Name}
	err = s.op(ctx, OpScript, cmds, write, func(ctx context.Context) error {
		var err error
		res, err = s.t.RunScript(ctx, sc)
		current(ctx).failedSteps = res.Failed
		return s.leave(ctx, err)
	})
	return res, err
}
