package connector

import (
	"cmp"
	"context"
	"iter"
	"slices"

	"github.com/gatework/net-connector/terminal"
	"github.com/gatework/netops/v2/change"
	"github.com/gatework/netops/v2/secret"
)

// OpPreflight identifies a batch check that cannot send any device bytes.
const OpPreflight OpKind = "preflight"

// Preflight validates a group of separate Write calls and their optional
// checkpoint and save before the first change. Nothing is reserved: live
// guards and send policies always run again at dispatch.
func (s *Session) Preflight(ctx context.Context, commands []change.Command, checkpoint string, save bool) (err error) {
	lines := commandList{lines: slices.Clone(commands)}
	ctx, done, err := s.acquireOp(ctx, &operation{kind: OpPreflight, save: save}, false)
	if err != nil {
		return err
	}
	defer func() { done(err) }()
	return s.op(ctx, OpPreflight, nil, true, func(ctx context.Context) error {
		if err := s.reviewSeparate(ctx, OpWrite, lines); err != nil {
			return err
		}
		_, err := s.planExtras(ctx, checkpoint, save)
		return err
	})
}

// Validate the entire input first. Each independent call then gets its
// own operation check and a single command at step one.
func (s *Session) reviewSeparate(ctx context.Context, kind OpKind, commands commandList) error {
	ctx = reviewContext(ctx, kind, true)
	if err := s.validateCommands(ctx, commands); err != nil {
		return err
	}
	if len(s.life.policies) == 0 {
		return s.allowed(ctx, true)
	}
	filtered := callbackFor(ctx)
	for _, cmd := range commands.all() {
		if err := s.checkWith(ctx, filtered, Check{Phase: CheckOperation}); err != nil {
			return err
		}
		check := preview(cmd)
		check.Step = 1
		if err := s.reviewStep(ctx, filtered, check); err != nil {
			return err
		}
	}
	return nil
}

// PreflightApply checks the same operations as Apply without contacting the
// device. Use it before taking an application-managed candidate lock.
func (s *Session) PreflightApply(ctx context.Context, set ConfigSet) (err error) {
	set.Lines = slices.Clone(set.Lines)
	ctx, done, err := s.acquireOp(ctx, &operation{kind: OpPreflight, save: set.Save}, false)
	if err != nil {
		return err
	}
	defer func() { done(err) }()
	return s.op(ctx, OpPreflight, nil, true, func(ctx context.Context) error {
		_, err := s.prepareApply(reviewContext(ctx, OpApply, true), set)
		return err
	})
}

// A preview attributes policy decisions to the eventual operation, without
// emitting a fictitious execution or allocating a new operation ID.
func reviewContext(ctx context.Context, kind OpKind, write bool) context.Context {
	parent := current(ctx)
	// Keep the owner in the chain so interrupted reviews reach its completion.
	op := &operation{callback: parent.callback, id: parent.id, parent: parent, kind: kind, write: write, via: parent.via, save: parent.save}
	// Independent calls do not inherit a later Save. Apply and its
	// children share the batch's save intent throughout execution.
	if parent.kind == OpPreflight && kind != OpApply {
		op.save = kind == OpSave
	}
	return context.WithValue(ctx, operationKey{}, op)
}

// commandList borrows either terminal steps or the frozen configuration
// lines. Each pass constructs its iterator locally, keeping it on the stack.
type commandList struct {
	steps []terminal.Command
	lines []change.Command
	mode  terminal.Mode
}

// all projects the same commands for validation, policy and execution.
// Only the first line may enter configuration mode. Re-entering it later
// would lose any subview selected by an earlier command.
func (c commandList) all() iter.Seq2[int, terminal.Command] {
	return func(yield func(int, terminal.Command) bool) {
		if c.steps != nil {
			slices.All(c.steps)(yield)
			return
		}
		for i, line := range c.lines {
			cmd := terminal.Command{Text: line.Text, Sensitive: line.Sensitive, Mode: c.mode}
			if i > 0 && c.mode == terminal.ModeConfigSub {
				cmd.RequireMode = c.mode
			}
			if !yield(i, cmd) {
				return
			}
		}
	}
}

type runningPlan struct {
	checkpoint, save, rollback *procedurePlan
}

func (s *Session) planExtras(ctx context.Context, checkpoint string, save bool) (plan runningPlan, err error) {
	if checkpoint != "" {
		if plan.checkpoint, err = s.planCheckpoint(ctx, OpCheckpoint, checkpoint); err != nil {
			return runningPlan{}, err
		}
	}
	if save {
		plan.save, err = s.planSave(ctx, "")
	}
	return plan, err
}

func preview(cmd terminal.Command) terminal.CommandCheck {
	text := cmd.Text
	if cmd.Sensitive {
		text = secret.Mask
	}
	return terminal.CommandCheck{Text: text, Sensitive: cmd.Sensitive, Mode: cmp.Or(cmd.Mode, cmd.RequireMode), Risk: cmd.Allow}
}
