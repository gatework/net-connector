package connector

import (
	"context"
	"encoding/json"

	"github.com/gatework/net-connector/driver"
	"github.com/gatework/net-connector/internal/extension"
	"github.com/gatework/net-connector/terminal"
	"github.com/gatework/netops/v2/evidence"
	"github.com/gatework/netops/v2/failure"
	"github.com/gatework/netops/v2/ops"
)

// SaveDigest binds approval to the canonical platform and complete procedure,
// including prompts, automatic replies, modes, deadlines and success rules.
// Callers must also bind the inventory target and current running configuration.
func SaveDigest(d driver.Driver) (evidence.Digest, error) {
	if extension.Nil(d) {
		return "", failure.New(failure.CodeInvalid, "connector: save driver")
	}
	sv, ok := driver.As[driver.Saver](d)
	if !ok {
		return "", failure.New(failure.CodeUnsupported, "connector: save")
	}
	platform := d.Platform()
	p := sv.SaveProcedure()
	if err := p.Validate(); err != nil {
		return "", failure.Wrap(failure.CodeInvalid, "connector: save procedure", err)
	}
	return saveDigest(platform, p)
}

func saveDigest(platform string, p terminal.Procedure) (evidence.Digest, error) {
	// The public JSON projection omits per-command secret values. Refuse
	// such a procedure rather than approving two different dialogues alike.
	for _, cmd := range p.Steps {
		for _, rule := range cmd.Rules {
			if !rule.Reply.Value.Empty() {
				return "", failure.New(failure.CodeInvalid, "connector: save procedure").Because("secret_reply")
			}
		}
	}
	data, err := json.Marshal(p)
	if err != nil {
		return "", failure.Wrap(failure.CodeInvalid, "connector: save procedure", err)
	}
	return evidence.NewHasher("net-connector/save/v1").String("platform", platform).String("procedure", string(data)).Sum(), nil
}

// Save persists the running configuration as part of an authorized deployment.
// Positive acknowledgement does not prove the contents of the startup file.
func (s *Session) Save(ctx context.Context) (ops.SaveReceipt, error) {
	return s.save(ctx, "", nil)
}

// CheckSave verifies the current driver's procedure before a preceding
// script is sent. It cannot write to the transport. SaveReviewed repeats
// this check on the frozen procedure at dispatch.
func (s *Session) CheckSave(ctx context.Context, approved evidence.Digest) (err error) {
	if !approved.Valid() {
		return failure.New(failure.CodeInvalid, "connector: save approval")
	}
	ctx, done, err := s.acquireOp(ctx, &operation{kind: OpPreflight, save: true}, false)
	if err != nil {
		return err
	}
	defer func() { done(err) }()
	_, err = s.planSave(ctx, approved)
	return err
}

// Both the digest and the compiled plan come from the same declaration,
// before any policy can run. Keep the v1 encoding of the original fields.
func (s *Session) planSave(ctx context.Context, approved evidence.Digest) (*procedurePlan, error) {
	sv, ok := driver.As[driver.Saver](s.drv)
	if !ok {
		return nil, failure.New(failure.CodeUnsupported, "connector: save")
	}
	platform := s.drv.Platform()
	p := sv.SaveProcedure()
	compiled, err := s.compileProcedure(p)
	if err != nil {
		return nil, err
	}
	if approved != "" {
		actual, err := saveDigest(platform, p)
		if err != nil {
			return nil, err
		}
		if approved != actual {
			return nil, failure.New(failure.CodeDrifted, "connector: save").Because("procedure_changed")
		}
	}
	return s.reviewProcedure(ctx, OpSave, compiled, true)
}

// SaveReviewed executes the exact procedure identified by approved. After
// admission and policy checks, beforeSend must durably register the attempt
// before its first business command can enter the transport. A callback error
// aborts the operation. The callback must not re-enter the session.
func (s *Session) SaveReviewed(ctx context.Context, approved evidence.Digest, beforeSend func(context.Context) error) (ops.SaveReceipt, error) {
	if !approved.Valid() || beforeSend == nil {
		return ops.SaveReceipt{}, failure.New(failure.CodeInvalid, "connector: save approval")
	}
	return s.save(ctx, approved, beforeSend)
}

func (s *Session) save(ctx context.Context, approved evidence.Digest, beforeSend func(context.Context) error) (receipt ops.SaveReceipt, err error) {
	ctx, done, err := s.acquireOp(ctx, &operation{kind: OpSave, save: true}, false)
	if err != nil {
		return receipt, err
	}
	defer func() { done(err) }()
	plan, err := s.planSave(ctx, approved)
	if err != nil {
		return receipt, err
	}
	if beforeSend != nil {
		current(ctx).beforeSend = beforeSend
	}
	stage, err := s.executeStage(ctx, plan)
	return ops.SaveReceipt{
		Attempted: stage.Attempted, Sent: stage.Sent,
		Confirmed: stage.Status == StageConfirmed,
		Uncertain: stage.NeedsReview(),
	}, err
}
