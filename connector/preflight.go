package connector

import (
	"context"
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
	lines := changeLines(slices.Clone(commands), terminal.ModeAny)
	ctx, done, err := s.acquireOp(ctx, &operation{kind: OpPreflight, save: save}, false)
	if err != nil {
		return err
	}
	defer func() { done(err) }()
	return s.op(ctx, OpPreflight, nil, true, func(ctx context.Context) error {
		// Reuse the checks of individual Write calls, including policies
		// that intentionally apply only to OpWrite.
		if err := s.plan(reviewContext(ctx, OpWrite, true), lines); err != nil {
			return err
		}
		_, err := s.planExtras(ctx, checkpoint, save)
		return err
	})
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
	op := &operation{callback: parent.callback, id: parent.id, parent: parent.parent, kind: kind, write: write, via: parent.via, save: parent.save}
	return context.WithValue(ctx, operationKey{}, op)
}

// A commandList lets validation and policy checks walk the same frozen
// input without allocating a full terminal.Command per configuration line.
type commandList struct {
	count int
	at    func(int) terminal.Command
}

func changeLines(lines []change.Command, mode terminal.Mode) commandList {
	return commandList{count: len(lines), at: func(i int) terminal.Command {
		line := lines[i]
		return terminal.Command{Text: line.Text, Sensitive: line.Sensitive, Mode: mode}
	}}
}

func steps(commands []terminal.Command) commandList {
	if len(commands) == 0 {
		return commandList{}
	}
	return commandList{count: len(commands), at: func(i int) terminal.Command { return commands[i] }}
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
		plan.save, err = s.planSave(ctx)
	}
	return plan, err
}

func preview(cmd terminal.Command) terminal.CommandCheck {
	text := cmd.Text
	if cmd.Sensitive {
		text = secret.Mask
	}
	return terminal.CommandCheck{Text: text, Sensitive: cmd.Sensitive, Mode: cmd.Mode, Risk: cmd.Allow}
}
