package connector

import (
	"context"

	"github.com/gatework/net-connector/terminal"
)

// plan consumes a repeatable projection of an immutable input. Complete
// all validation before handing even the first line to an application.
func (s *Session) plan(ctx context.Context, commands commandList) error {
	if err := s.validateCommands(ctx, commands); err != nil {
		return err
	}
	if err := s.check(ctx, Check{Phase: CheckOperation}); err != nil {
		return err
	}
	return s.review(ctx, commands)
}

func (s *Session) validateCommands(ctx context.Context, commands commandList) error {
	for _, cmd := range commands.all() {
		if s.candidatePlatform {
			if err := s.checkRaw(ctx, cmd); err != nil {
				return err
			}
		}
		if err := s.t.ValidateCommand(cmd); err != nil {
			return err
		}
	}
	return nil
}

func (s *Session) review(ctx context.Context, commands commandList) error {
	if len(s.life.policies) == 0 || len(commands.lines)+len(commands.steps) == 0 {
		return nil
	}
	filtered := callbackFor(ctx)
	for i, command := range commands.all() {
		cmd := preview(command)
		cmd.Step = i + 1
		if err := s.reviewStep(ctx, filtered, cmd); err != nil {
			return err
		}
	}
	return nil
}

// A compiled dialogue only exposes the business commands visible to policy.
type reviewedCommands interface {
	Checks() []terminal.CommandCheck
}

func (s *Session) reviewChecks(ctx context.Context, plan reviewedCommands) error {
	if len(s.life.policies) == 0 {
		return nil
	}
	filtered := callbackFor(ctx)
	for _, cmd := range plan.Checks() {
		if err := s.reviewStep(ctx, filtered, cmd); err != nil {
			return err
		}
	}
	return nil
}

func (s *Session) reviewStep(ctx, filtered context.Context, cmd terminal.CommandCheck) error {
	return s.checkWith(ctx, filtered, Check{Phase: CheckPlan, Step: cmd.Step, Text: cmd.Text, Sensitive: cmd.Sensitive, Mode: cmd.Mode, Risk: cmd.Risk})
}

func (s *Session) op(ctx context.Context, kind OpKind, commands []terminal.Command, write bool, fn func(context.Context) error) error {
	return s.perform(ctx, kind, write, func(ctx context.Context) error {
		if err := s.plan(ctx, commandList{steps: commands}); err != nil {
			return err
		}
		return fn(ctx)
	})
}

// perform supplies a child operation only for nested execution. A preview
// never becomes a send authorization, even on the same session.
func (s *Session) perform(ctx context.Context, kind OpKind, write bool, fn func(context.Context) error) (err error) {
	if current(ctx).kind != kind {
		ctx = s.start(ctx, kind)
		defer func() { s.finish(ctx, err) }()
	}
	current(ctx).write = write
	if err := s.allowed(ctx, write); err != nil {
		return err
	}
	return fn(ctx)
}

func readCommands(lines []string) []terminal.Command {
	commands := make([]terminal.Command, len(lines))
	for i, line := range lines {
		commands[i].Text = line
	}
	return commands
}
