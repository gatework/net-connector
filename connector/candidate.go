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
			if err != nil {
				return err
			}
			out = append(out, LineResult{Command: display[i], Verdict: r.Verdict, Reason: r.Reason()})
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
// A failed commit leaves the device's candidate discarded.
func (c *Candidate) Commit(ctx context.Context, o driver.CommitOptions) (Commit, error) {
	if err := c.open("connector: candidate commit"); err != nil {
		return Commit{}, err
	}
	p, err := c.drv.CommitCandidate(o)
	if err != nil {
		return Commit{}, failure.Wrap(failure.CodeInvalid, "connector: candidate commit", err)
	}
	c.done = true
	rec, err := c.s.opReceipt(ctx, OpCandidateCommit, texts(p.Steps...), true, func(ctx context.Context) (terminal.Receipt, error) {
		return c.s.t.Execute(ctx, p)
	})
	if err != nil {
		return Commit{Receipt: rec}, c.s.leave(ctx, err)
	}
	out := Commit{Receipt: rec}
	if o.Confirm > 0 {
		out.Deadline = c.s.pend(rec, o.Confirm)
	}
	return out, nil
}

// Discard drops the candidate and ends it.
func (c *Candidate) Discard(ctx context.Context) error {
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
	if err != nil {
		return rec, s.leave(ctx, err)
	}
	s.pending = time.Time{}
	return rec, nil
}

// PendingCommit returns when a commit this session made rolls back unless
// confirmed.
func (s *Session) PendingCommit() (time.Time, bool) { return s.pending, !s.pending.IsZero() }

// pend records a commit that waits for confirmation and returns its
// deadline, from the minutes the device reported.
func (s *Session) pend(rec terminal.Receipt, minutes int) time.Time {
	if v, err := strconv.Atoi(rec.Values["minutes"]); err == nil && v > 0 {
		minutes = v
	}
	s.pending = s.now().Add(time.Duration(minutes) * time.Minute)
	return s.pending
}

// leave returns to a non-configuration mode after a failed candidate
// operation, so the session stays usable.
func (s *Session) leave(ctx context.Context, err error) error {
	if s.t.Configuring() && s.t.Healthy() {
		return errors.Join(err, s.t.Leave(ctx))
	}
	return err
}
