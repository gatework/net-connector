package connector

import (
	"context"
	"slices"

	"github.com/gatework/net-connector/driver"
	"github.com/gatework/net-connector/terminal"
	"github.com/gatework/netops/change"
	"github.com/gatework/netops/failure"
	"github.com/gatework/netops/secret"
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
		return s.planExtras(ctx, checkpoint, save)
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
	op := &operation{id: parent.id, kind: kind, write: write, via: parent.via, save: parent.save}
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
	return commandList{count: len(commands), at: func(i int) terminal.Command { return commands[i] }}
}

func (s *Session) planExtras(ctx context.Context, checkpoint string, save bool) error {
	if checkpoint != "" {
		cp, ok := driver.As[driver.Checkpointer](s.drv)
		if !ok {
			return failure.New(failure.CodeUnsupported, "connector: checkpoint")
		}
		p, err := cp.CheckpointProcedure(checkpoint)
		if err != nil {
			return failure.Wrap(failure.CodeInvalid, "connector: checkpoint", err)
		}
		if err := s.planProcedure(ctx, OpCheckpoint, p, true); err != nil {
			return err
		}
	}
	if save {
		sv, ok := driver.As[driver.Saver](s.drv)
		if !ok {
			return failure.New(failure.CodeUnsupported, "connector: save")
		}
		return s.planProcedure(ctx, OpSave, sv.SaveProcedure(), true)
	}
	return nil
}

// Plan a dependent procedure before a preceding change. Cache only the policy view.
// Every actual send is independently checked, including masked commands.
func (s *Session) planProcedure(ctx context.Context, kind OpKind, p terminal.Procedure, write bool) error {
	if err := p.Validate(); err != nil {
		return failure.Wrap(failure.CodeInvalid, "connector: procedure", err)
	}
	if len(s.life.policies) == 0 {
		return nil
	}
	parent := current(ctx)
	if err := s.plan(reviewContext(ctx, kind, write), steps(p.Steps)); err != nil {
		return err
	}
	if parent.reviewed == nil {
		parent.reviewed = make(map[OpKind][]terminal.CommandCheck)
	}
	seen := make([]terminal.CommandCheck, len(p.Steps))
	for i, cmd := range p.Steps {
		seen[i] = preview(cmd)
	}
	parent.reviewed[kind] = seen
	return nil
}

func preview(cmd terminal.Command) terminal.CommandCheck {
	text := cmd.Text
	if cmd.Sensitive {
		text = secret.Mask
	}
	return terminal.CommandCheck{Text: text, Sensitive: cmd.Sensitive, Mode: cmd.Mode, Risk: cmd.Allow}
}

func sameCommand(a terminal.CommandCheck, b terminal.Command) bool { return a == preview(b) }
