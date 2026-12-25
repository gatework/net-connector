package connector

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"time"

	"github.com/gatework/net-connector/driver"
	"github.com/gatework/net-connector/terminal"
	"github.com/gatework/netops/change"
	"github.com/gatework/netops/failure"
)

// Candidate operations a hook sees.
const (
	OpCandidateOpen    OpKind = "candidate_open"
	OpCandidateLoad    OpKind = "candidate_load"
	OpCandidateCommit  OpKind = "candidate_commit"
	OpCandidateDiscard OpKind = "candidate_discard"
	OpConfirm          OpKind = "confirm"
)

// Candidate owns the session's private configuration until it is committed,
// discarded or closed. While it is open, ordinary session operations fail
// with CodeBusy. Closing the session itself discards the candidate.
type Candidate struct {
	s   *Session
	drv driver.Candidate
}

// Commit is a committed candidate.
type Commit struct {
	Receipt terminal.Receipt
	// Deadline, when set, is when the device rolls the commit back unless
	// Session.ConfirmCommit confirms it first.
	Deadline time.Time
}

// Pending reports whether the commit waits for confirmation.
func (c Commit) Pending() bool { return !c.Deadline.IsZero() }

// Candidate opens a private candidate. HA standbys and identity
// mismatches refuse.
func (s *Session) Candidate(ctx context.Context) (result *Candidate, err error) {
	ctx, done, err := s.acquire(ctx, OpCandidateOpen, false)
	if err != nil {
		return nil, err
	}
	defer func() { done(err) }()

	cd, ok := driver.As[driver.Candidate](s.drv)
	if !ok {
		return nil, failure.New(failure.CodeUnsupported, "connector: candidate")
	}
	c := &Candidate{s: s, drv: cd}
	p := cd.OpenCandidate()
	_, err = s.opReceipt(ctx, OpCandidateOpen, p.Steps, true, func(ctx context.Context) (terminal.Receipt, error) {
		if s.t.Configuring() {
			return terminal.Receipt{}, failure.New(failure.CodeBusy, "connector: candidate").Because("already_configuring")
		}
		rec, err := s.t.Execute(ctx, p)
		if err != nil {
			return c.finish(rec, s.leave(ctx, err))
		}
		if !s.t.Configuring() {
			return rec, candidateModeError()
		}
		s.candidate = c
		return rec, nil
	})
	if err != nil {
		return nil, err
	}
	return c, nil
}

// Load validates all commands before merging lines into the candidate.
// A device rejection stops the load and returns CodeRejected with the
// results so far. The candidate stays open for Discard.
func (c *Candidate) Load(ctx context.Context, lines ...change.Command) (result []LineResult, err error) {
	if c.s.instrumented() {
		lines = slices.Clone(lines)
	}
	ctx, done, err := c.s.acquire(ctx, OpCandidateLoad, true)
	if err != nil {
		return nil, err
	}
	defer func() { done(err) }()

	if err := c.open("connector: candidate load"); err != nil {
		return nil, err
	}
	texts := make([]string, len(lines))
	for i, l := range lines {
		texts[i] = l.Text
	}
	cmds := slices.Clone(c.drv.LoadCandidate(texts))
	if len(cmds) != len(lines) {
		return nil, failure.New(failure.CodeProtocol, "connector: candidate load")
	}
	display := make([]string, len(lines))
	for i, line := range lines {
		line.Sensitive = line.Sensitive || cmds[i].Sensitive
		cmds[i].Sensitive = line.Sensitive
		display[i] = line.Display()
	}
	var out []LineResult
	err = c.s.op(ctx, OpCandidateLoad, cmds, true, func(ctx context.Context) error {
		for i, cmd := range cmds {
			r, err := c.s.t.Run(ctx, cmd)
			out = appendLine(out, i, display[i], r, err)
			if !c.s.t.Configuring() {
				c.s.candidate = nil
				return errors.Join(err, candidateModeError())
			}
			if err != nil {
				if !c.s.t.Healthy() {
					c.s.candidate = nil
				}
				return err
			}
			if !r.OK() {
				return rejectedBecause(r.Reason())
			}
		}
		return nil
	})
	return out, err
}

// Commit checks and commits the candidate and ends it. With o.Confirm the
// device rolls back after that many minutes unless Session.ConfirmCommit
// confirms; verify the device (for example over a new session) first.
// If cleanup fails after the commit was acknowledged, the result retains
// the device evidence and any rollback deadline.
func (c *Candidate) Commit(ctx context.Context, o driver.CommitOptions) (result Commit, err error) {
	ctx, done, err := c.s.acquire(ctx, OpCandidateCommit, true)
	if err != nil {
		return Commit{}, err
	}
	defer func() { done(err) }()

	if err := c.open("connector: candidate commit"); err != nil {
		return Commit{}, err
	}
	if err := c.s.checkCommitOptions(o); err != nil {
		return Commit{}, err
	}
	p, err := c.drv.CommitCandidate(o)
	if err != nil {
		return Commit{}, failure.Wrap(failure.CodeInvalid, "connector: candidate commit", err)
	}
	rec, err := c.s.opReceipt(ctx, OpCandidateCommit, p.Steps, true, func(ctx context.Context) (terminal.Receipt, error) {
		rec, err := c.s.executeCommit(ctx, p, o)
		if err == nil || len(rec.Responses) > 0 {
			err = c.s.leave(ctx, err)
		}
		return c.finish(rec, err)
	})
	return Commit{Receipt: rec, Deadline: rec.Deadline}, err
}

// Discard drops the candidate and ends it.
func (c *Candidate) Discard(ctx context.Context) (err error) {
	ctx, done, err := c.s.acquire(ctx, OpCandidateDiscard, true)
	if err != nil {
		// Closing the session already discards its private candidate.
		if failure.Primary(err) == failure.CodeClosed {
			return nil
		}
		return err
	}
	defer func() { done(err) }()

	if c.s.candidate != c {
		return nil
	}
	p := c.drv.DiscardCandidate()
	_, err = c.s.opReceipt(ctx, OpCandidateDiscard, p.Steps, true, func(ctx context.Context) (terminal.Receipt, error) {
		return c.finish(c.s.t.Execute(ctx, p))
	})
	return err
}

// Close discards the candidate unless it was committed or discarded.
func (c *Candidate) Close(ctx context.Context) error { return c.Discard(ctx) }

func (c *Candidate) open(op string) error {
	if c.s.candidate != c {
		return failure.New(failure.CodeInvalid, op).Because("candidate_closed")
	}
	return nil
}

// finish releases ownership after a terminal procedure. If no step was
// sent and the candidate is still usable, it remains open. When cleanup
// cannot prove that we left, closing the stream drops the private candidate.
func (c *Candidate) finish(rec terminal.Receipt, err error) (terminal.Receipt, error) {
	s := c.s
	inCandidate := s.t.Configuring() && s.t.Healthy()
	if err != nil && len(rec.Responses) == 0 && inCandidate {
		return rec, err
	}
	s.candidate = nil
	if inCandidate {
		if err == nil {
			err = candidateModeError()
		}
		err = errors.Join(err, closeError(s.t.Close()))
	}
	return rec, err
}

func candidateModeError() error {
	return failure.New(failure.CodeProtocol, "connector: candidate").Because("candidate_mode")
}

// ConfirmCommit confirms a pending commit made with CommitOptions.Confirm.
func (s *Session) ConfirmCommit(ctx context.Context) (result terminal.Receipt, err error) {
	ctx, done, err := s.acquire(ctx, OpConfirm, false)
	if err != nil {
		return terminal.Receipt{}, err
	}
	defer func() { done(err) }()

	if err := s.guardWrite("connector: confirm"); err != nil {
		return terminal.Receipt{}, err
	}
	cf, ok := driver.As[driver.Confirmer](s.drv)
	if !ok {
		return terminal.Receipt{}, failure.New(failure.CodeUnsupported, "connector: confirm")
	}
	p := cf.ConfirmProcedure()
	return s.opReceipt(ctx, OpConfirm, p.Steps, true, func(ctx context.Context) (terminal.Receipt, error) {
		rec, err := s.t.Execute(ctx, p)
		if err == nil || rec.Evidence == "commit_ok" {
			s.pending.Store(nil)
		}
		if err != nil && len(rec.Responses) > 0 {
			err = s.leave(ctx, err)
		}
		return rec, err
	})
}

// PendingCommit returns when a commit this session made rolls back unless
// confirmed.
func (s *Session) PendingCommit() (time.Time, bool) {
	if deadline := s.pending.Load(); deadline != nil {
		return *deadline, true
	}
	return time.Time{}, false
}

func (s *Session) checkCommitOptions(o driver.CommitOptions) error {
	if o.Confirm < 0 {
		return failure.New(failure.CodeInvalid, "connector: commit").Because("confirm_minutes")
	}
	if _, ok := driver.As[driver.Confirmer](s.drv); o.Confirm > 0 && !ok {
		return failure.New(failure.CodeUnsupported, "connector: commit").Because("confirmed_commit")
	}
	return nil
}

func (s *Session) executeCommit(ctx context.Context, p terminal.Procedure, o driver.CommitOptions) (terminal.Receipt, error) {
	rec, err := s.t.Execute(ctx, p)
	if o.Confirm > 0 && err == nil && rec.Evidence != "commit_pending" {
		return rec, failure.New(failure.CodeUnconfirmed, "connector: commit").Because("confirmed_commit")
	}
	if o.Confirm > 0 && rec.Evidence == "commit_pending" {
		minutes, parseErr := strconv.Atoi(rec.Values["minutes"])
		if parseErr != nil || minutes <= 0 || minutes > int((1<<63-1)/time.Minute) {
			return rec, errors.Join(err, failure.New(failure.CodeUnconfirmed, "connector: commit").Because("confirm_minutes"))
		}
		deadline := rec.SentAt.Add(time.Duration(minutes) * time.Minute)
		s.pending.Store(&deadline)
		rec.Deadline = deadline
	}
	return rec, err
}

// leave returns a synchronized session to operational mode, preserving
// both the operation error and any cleanup failure.
func (s *Session) leave(ctx context.Context, err error) error {
	return errors.Join(err, s.restore(ctx))
}
