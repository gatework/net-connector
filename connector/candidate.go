package connector

import (
	"context"
	"errors"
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

// Candidate is an open private candidate configuration, in the manner of
// NAPALM's load_merge_candidate/commit_config/discard_config: load lines,
// then commit or discard. It ends with Commit, Discard or Close; closing an
// uncommitted candidate discards it. It belongs to its Session and is not
// safe for concurrent use.
type Candidate struct {
	s      *Session
	drv    driver.Candidate
	loaded int
	done   bool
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
func (s *Session) Candidate(ctx context.Context) (*Candidate, error) {
	if err := s.acquireOperation(); err != nil {
		return nil, err
	}
	defer s.operation.Unlock()

	cd, ok := driver.As[driver.Candidate](s.drv)
	if !ok {
		return nil, failure.New(failure.CodeUnsupported, "connector: candidate")
	}
	p := cd.OpenCandidate()
	_, err := s.opReceipt(ctx, OpCandidateOpen, texts(p.Steps...), true, func(ctx context.Context) (terminal.Receipt, error) {
		return s.t.Execute(ctx, p)
	})
	if err != nil {
		return nil, s.leave(ctx, err)
	}
	return &Candidate{s: s, drv: cd}, nil
}

// Load merges lines into the candidate. A rejected line stops the load and
// is returned as a CodeRejected error with the results so far; the
// candidate stays open for Discard.
func (c *Candidate) Load(ctx context.Context, lines ...change.Command) ([]LineResult, error) {
	if err := c.s.acquireOperation(); err != nil {
		return nil, err
	}
	defer c.s.operation.Unlock()

	if err := c.open("connector: candidate load"); err != nil {
		return nil, err
	}
	texts := make([]string, len(lines))
	display := make([]string, len(lines))
	for i, l := range lines {
		texts[i], display[i] = l.Text, l.Display()
	}
	cmds := c.drv.LoadCandidate(texts)
	if len(cmds) != len(lines) {
		return nil, failure.New(failure.CodeProtocol, "connector: candidate load")
	}
	var out []LineResult
	err := c.s.op(ctx, OpCandidateLoad, display, true, func(ctx context.Context) error {
		for i, cmd := range cmds {
			cmd.Sensitive = lines[i].Sensitive
			r, err := c.s.t.Run(ctx, cmd)
			out = appendLine(out, i, display[i], r, err)
			if err != nil {
				return err
			}
			if !r.OK() {
				return rejectedBecause(r.Reason())
			}
			c.loaded++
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
func (c *Candidate) Commit(ctx context.Context, o driver.CommitOptions) (Commit, error) {
	if err := c.s.acquireOperation(); err != nil {
		return Commit{}, err
	}
	defer c.s.operation.Unlock()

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
	c.done = true
	rec, err := c.s.opReceipt(ctx, OpCandidateCommit, texts(p.Steps...), true, func(ctx context.Context) (terminal.Receipt, error) {
		return c.s.executeCommit(ctx, p, o)
	})
	out := Commit{Receipt: rec, Deadline: rec.Deadline}
	if err != nil {
		return out, c.s.leave(ctx, err)
	}
	return out, nil
}

// Discard drops the candidate and ends it.
func (c *Candidate) Discard(ctx context.Context) error {
	if err := c.s.acquireOperation(); err != nil {
		return err
	}
	defer c.s.operation.Unlock()

	if c.done {
		return nil
	}
	c.done = true
	p := c.drv.DiscardCandidate()
	_, err := c.s.opReceipt(ctx, OpCandidateDiscard, texts(p.Steps...), false, func(ctx context.Context) (terminal.Receipt, error) {
		return c.s.t.Execute(ctx, p)
	})
	return c.s.leave(ctx, err)
}

// Close discards the candidate unless it was committed or discarded.
func (c *Candidate) Close(ctx context.Context) error { return c.Discard(ctx) }

func (c *Candidate) open(op string) error {
	if c.done {
		return failure.New(failure.CodeInvalid, op).Because("candidate_closed")
	}
	return nil
}

// ConfirmCommit confirms a pending commit made with CommitOptions.Confirm.
func (s *Session) ConfirmCommit(ctx context.Context) (terminal.Receipt, error) {
	if err := s.acquireOperation(); err != nil {
		return terminal.Receipt{}, err
	}
	defer s.operation.Unlock()

	if err := s.guardWrite("connector: confirm"); err != nil {
		return terminal.Receipt{}, err
	}
	cf, ok := driver.As[driver.Confirmer](s.drv)
	if !ok {
		return terminal.Receipt{}, failure.New(failure.CodeUnsupported, "connector: confirm")
	}
	p := cf.ConfirmProcedure()
	rec, err := s.opReceipt(ctx, OpConfirm, texts(p.Steps...), true, func(ctx context.Context) (terminal.Receipt, error) {
		return s.t.Execute(ctx, p)
	})
	if err == nil || rec.Evidence == "commit_ok" {
		s.pending = time.Time{}
	}
	if err != nil {
		return rec, s.leave(ctx, err)
	}
	return rec, nil
}

// PendingCommit returns when a commit this session made rolls back unless
// confirmed.
func (s *Session) PendingCommit() (time.Time, bool) { return s.pending, !s.pending.IsZero() }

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
		rec.Deadline = rec.SentAt.Add(time.Duration(minutes) * time.Minute)
		s.pending = rec.Deadline
	}
	return rec, err
}

// leave returns to a non-configuration mode after a failed candidate
// operation, so the session stays usable.
func (s *Session) leave(ctx context.Context, err error) error {
	if s.t.Configuring() && s.t.Healthy() {
		return errors.Join(err, s.t.Leave(ctx))
	}
	return err
}
