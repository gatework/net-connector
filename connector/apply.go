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
	"github.com/gatework/netops/secret"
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

// Apply sends a block of configuration. On candidate platforms it loads
// and commits the block atomically; elsewhere it enters configuration
// mode once, sends each line and records the device's verdict, follows
// the error policy, leaves configuration mode and optionally saves. Any
// rejection is returned as a CodeRejected error with the first line's
// reason, alongside the report; a session failure stops at once.
func (s *Session) Apply(ctx context.Context, set ConfigSet) (ApplyReport, error) {
	if err := s.acquireOperation(); err != nil {
		return ApplyReport{}, err
	}
	defer s.operation.Unlock()

	var rep ApplyReport
	lines := make([]string, len(set.Lines))
	for i, l := range set.Lines {
		lines[i] = l.Display()
	}
	err := s.perform(ctx, OpApply, lines, true, func(ctx context.Context) (*terminal.Receipt, error) {
		var err error
		rep, err = s.apply(ctx, set)
		return rep.Commit, err
	})
	return rep, err
}

func (s *Session) apply(ctx context.Context, set ConfigSet) (ApplyReport, error) {
	var rep ApplyReport
	if len(set.Lines) == 0 {
		return rep, failure.New(failure.CodeInvalid, "connector: apply").Because("empty")
	}
	if set.OnError > RollbackOnError || set.Commit.Confirm < 0 {
		return rep, failure.New(failure.CodeInvalid, "connector: apply").Because("invalid_options")
	}
	_, commits := driver.As[driver.Committer](s.drv)
	if set.OnError == RollbackOnError && (commits || set.Checkpoint == "" || !s.CanCheckpoint()) {
		return rep, failure.New(failure.CodeUnsupported, "connector: apply").Because("rollback_needs_checkpoint")
	}
	if commits {
		if set.Checkpoint != "" {
			return rep, failure.New(failure.CodeUnsupported, "connector: apply").Because("candidate_checkpoint")
		}
		return s.applyCandidate(ctx, set)
	}
	if set.Commit != (driver.CommitOptions{}) {
		return rep, failure.New(failure.CodeUnsupported, "connector: apply").Because("commit_options")
	}
	if _, ok := driver.As[driver.Saver](s.drv); set.Save && !ok {
		return rep, failure.New(failure.CodeUnsupported, "connector: apply").Because("save")
	}
	if set.Checkpoint != "" {
		if err := s.checkpoint(ctx, OpCheckpoint, set.Checkpoint, driver.Checkpointer.CheckpointProcedure); err != nil {
			return rep, err
		}
		rep.Checkpoint = set.Checkpoint
	}
	first, err := s.applyLines(ctx, set, &rep)
	if s.t.Configuring() && s.t.Healthy() {
		err = errors.Join(err, s.t.Leave(ctx))
	}
	if err != nil {
		return rep, err
	}
	if first != "" {
		if set.OnError == RollbackOnError {
			if rerr := s.checkpoint(ctx, OpRollback, set.Checkpoint, driver.Checkpointer.RollbackProcedure); rerr != nil {
				return rep, errors.Join(rejectedBecause(first), rerr)
			}
			rep.RolledBack = true
		}
		return rep, rejectedBecause(first)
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

func (s *Session) applyCandidate(ctx context.Context, set ConfigSet) (ApplyReport, error) {
	var rep ApplyReport
	if set.OnError == ContinueOnError {
		return rep, failure.New(failure.CodeUnsupported, "connector: apply").Because("candidate_is_atomic")
	}
	if slices.ContainsFunc(set.Lines, func(c change.Command) bool { return c.Sensitive }) {
		// A commit body is not masked line by line.
		return rep, failure.New(failure.CodeUnsupported, "connector: apply").Because("sensitive_commit")
	}
	body := make([]string, len(set.Lines))
	for i, l := range set.Lines {
		body[i] = l.Text
	}
	rec, err := s.commit(ctx, body, set.Commit)
	if rec.Procedure != "" {
		rep.Commit = &rec
	}
	rep.Saved = err == nil || rec.Evidence == "commit_ok" || rec.Evidence == "commit_pending"
	rep.Deadline = rec.Deadline
	return rep, err
}

func rejectedBecause(r terminal.Reason) error {
	return failure.New(failure.CodeRejected, "connector: apply").Because(string(r))
}

// RunScript runs an interactive script. A script with any step the
// platform does not declare read-only (or any configuration-mode step) is
// a change: HA standbys and identity mismatches refuse it before the
// first byte is sent.
func (s *Session) RunScript(ctx context.Context, sc terminal.Script) (terminal.ScriptResult, error) {
	if err := s.acquireOperation(); err != nil {
		return terminal.ScriptResult{}, err
	}
	defer s.operation.Unlock()

	write := slices.ContainsFunc(sc.Steps, func(st terminal.ScriptStep) bool {
		return s.t.ModeConfiguring(st.Mode) || !ReadOnly(s.drv, st.Send)
	})
	cmds := make([]string, len(sc.Steps))
	for i, st := range sc.Steps {
		cmds[i] = st.Send
		if st.Sensitive {
			cmds[i] = secret.Mask
		}
	}
	res := terminal.ScriptResult{Name: sc.Name}
	err := s.op(ctx, OpScript, cmds, write, func(ctx context.Context) error {
		var err error
		res, err = s.t.RunScript(ctx, sc)
		if s.t.Configuring() && s.t.Healthy() {
			err = errors.Join(err, s.t.Leave(ctx))
		}
		return err
	})
	return res, err
}
