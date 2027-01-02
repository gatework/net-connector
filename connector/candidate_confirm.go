package connector

import (
	"context"
	"errors"
	"net/netip"
	"strconv"
	"strings"
	"time"

	"github.com/gatework/net-connector/driver"
	"github.com/gatework/net-connector/terminal"
	"github.com/gatework/netops/v2/failure"
)

// CommitProof binds a driver-proven pending revision to the verified
// device. Preserve it with the reviewed change for reconnecting. It cannot
// substitute for the application's independent verification of the change.
type CommitProof struct {
	DeviceID string
	Mgmt     netip.Addr
	Platform string
	Host     string
	CommitID string
	Deadline time.Time
}

// PendingProof returns a copy of the pending commit observed on this session.
// Expiry alone does not prove that the device rolled back.
func (s *Session) PendingProof() (CommitProof, bool) {
	if p := s.pending.Load(); p != nil {
		return *p, true
	}
	return CommitProof{}, false
}

// PendingCommit reports the device rollback deadline as last observed.
func (s *Session) PendingCommit() (time.Time, bool) {
	proof, ok := s.PendingProof()
	return proof.Deadline, ok
}

func (s *Session) identified() bool {
	return s.dev.ID != "" && s.dev.Mgmt.IsValid() && s.matchesIdentity()
}

func (s *Session) checkProof(proof CommitProof) error {
	if !terminal.SafeWord(proof.CommitID) || len(proof.CommitID) > 128 || !proof.Deadline.After(s.now()) {
		return failure.New(failure.CodeInvalid, "connector: confirm").Because("invalid_commit_proof")
	}
	if !s.identified() || proof.DeviceID != s.dev.ID || proof.Mgmt != s.dev.Mgmt.Unmap() ||
		proof.Platform != s.drv.Platform() || !strings.EqualFold(proof.Host, s.dev.Name) {
		return failure.New(failure.CodeDrifted, "connector: confirm").Because("identity_mismatch")
	}
	if local, ok := s.PendingProof(); ok && (proof.CommitID != local.CommitID || !proof.Deadline.Equal(local.Deadline)) {
		return failure.New(failure.CodeDrifted, "connector: confirm").Because("commit_mismatch")
	}
	return nil
}

// ConfirmCommit confirms only the revision identified by proof. The
// driver must bind the confirmation on the device to that same identifier.
// It is safe to use a separate authenticated session to the same device.
func (s *Session) ConfirmCommit(ctx context.Context, proof CommitProof) (result terminal.Receipt, err error) {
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
		return terminal.Receipt{}, failure.New(failure.CodeUnsupported, "connector: confirm").Because("confirmed_commit")
	}
	if err := s.checkProof(proof); err != nil {
		return terminal.Receipt{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, proof.Deadline.Sub(s.now()))
	defer cancel()
	p, err := cf.ConfirmProcedure(proof.CommitID)
	if err != nil {
		return terminal.Receipt{}, failure.Wrap(failure.CodeInvalid, "connector: confirm", err)
	}
	current(ctx).proof = &proof
	return s.candidateProcedure(ctx, OpConfirm, p, func(ctx context.Context, p terminal.ProcedurePlan) (terminal.Receipt, error) {
		if err := s.checkProof(proof); err != nil {
			return terminal.Receipt{}, err
		}
		rec, err := s.t.ExecutePlan(ctx, p)
		if rec.Evidence == "commit_ok" && rec.Values["commit_id"] == proof.CommitID {
			s.pending.Store(nil)
		} else if rec.Evidence != "" || err == nil {
			rec.Evidence = ""
			err = errors.Join(err, failure.New(failure.CodeUnconfirmed, "connector: confirm").Because("commit_mismatch"))
		}
		if err != nil && len(rec.Responses) > 0 {
			err = s.leave(ctx, err)
		}
		return rec, err
	})
}

func (s *Session) checkCommitOptions(o driver.CommitOptions) error {
	if o.Confirm < 0 {
		return failure.New(failure.CodeInvalid, "connector: commit").Because("confirm_minutes")
	}
	if s.pending.Load() != nil {
		return failure.New(failure.CodeBusy, "connector: commit").Because("commit_already_pending")
	}
	if o.Confirm > 0 {
		if _, ok := driver.As[driver.Confirmer](s.drv); !ok {
			return failure.New(failure.CodeUnsupported, "connector: commit").Because("confirmed_commit")
		}
		if !s.identified() {
			return failure.New(failure.CodeDrifted, "connector: commit").Because("identity_mismatch")
		}
	}
	return nil
}

func (s *Session) executeCommit(ctx context.Context, p terminal.ProcedurePlan, o driver.CommitOptions) (terminal.Receipt, error) {
	rec, err := s.t.ExecutePlan(ctx, p)
	if rec.Evidence != "commit_pending" {
		if o.Confirm == 0 {
			return rec, err
		}
		// An ordinary acknowledgement does not establish rollback protection.
		rec.Evidence = ""
		if err == nil {
			err = failure.New(failure.CodeUnconfirmed, "connector: commit").Because("confirmed_commit")
		}
		return rec, err
	}
	minutes, parseErr := strconv.Atoi(rec.Values["minutes"])
	id := rec.Values["commit_id"]
	if parseErr != nil || minutes <= 0 || minutes > int((1<<63-1)/time.Minute) || o.Confirm > 0 && minutes > o.Confirm ||
		!terminal.SafeWord(id) || len(id) > 128 || rec.SentAt.IsZero() || !s.identified() {
		rec.Evidence = ""
		return rec, errors.Join(err, failure.New(failure.CodeUnconfirmed, "connector: commit").Because("invalid_commit_proof"))
	}
	rec.Deadline = rec.SentAt.Add(time.Duration(minutes) * time.Minute)
	proof := CommitProof{DeviceID: s.dev.ID, Mgmt: s.dev.Mgmt.Unmap(), Platform: s.drv.Platform(), Host: s.dev.Name, CommitID: id, Deadline: rec.Deadline}
	s.pending.Store(&proof)
	if o.Confirm == 0 {
		// The device proved a pending revision, not the requested durable
		// commit. Keep the deadline and block another commit until review.
		rec.Evidence = ""
		err = errors.Join(err, failure.New(failure.CodeUnconfirmed, "connector: commit").Because("commit_mismatch"))
	}
	return rec, err
}
