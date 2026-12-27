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
	// Written only by the admitted owner. A failed write may leave a subset staged.
	discardOnly bool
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
	_, err = s.candidateProcedure(ctx, OpCandidateOpen, p, func(ctx context.Context, p terminal.Procedure) (terminal.Receipt, error) {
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
// results so far. Once a failed load has reached the device, only Discard
// remains available. A load rejected before its first send is safe to correct.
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
	if err := c.s.guardWrite("connector: candidate load"); err != nil {
		return nil, err
	}
	if err := c.s.checkCommitBody(texts); err != nil {
		return nil, err
	}
	cmds := slices.Clone(c.drv.LoadCandidate(texts))
	if len(cmds) != len(lines) {
		return nil, failure.New(failure.CodeProtocol, "connector: candidate load")
	}
	display := make([]string, len(lines))
	for i, line := range lines {
		cmds[i] = cmds[i].Clone()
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
	if err != nil && len(out) > 0 && c.s.candidate == c {
		c.discardOnly = true
	}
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
	rec, err := c.s.candidateProcedure(ctx, OpCandidateCommit, p, func(ctx context.Context, p terminal.Procedure) (terminal.Receipt, error) {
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
	_, err = c.s.candidateProcedure(ctx, OpCandidateDiscard, p, func(ctx context.Context, p terminal.Procedure) (terminal.Receipt, error) {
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
	if c.discardOnly {
		return failure.New(failure.CodeInvalid, op).Because("candidate_discard_only")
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

// leave returns a synchronized session to operational mode, preserving
// both the operation error and any cleanup failure.
func (s *Session) leave(ctx context.Context, err error) error {
	return errors.Join(err, s.restore(ctx))
}
