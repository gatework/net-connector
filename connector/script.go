package connector

import (
	"context"
	"maps"
	"slices"

	"github.com/gatework/net-connector/terminal"
	"github.com/gatework/netops/v2/failure"
)

// RunScript runs an interactive script. A step with a configurable reply,
// a continued dialogue or a template whose final command is unknown needs
// a writable session, as does any step the platform classifies as a change.
func (s *Session) RunScript(ctx context.Context, sc terminal.Script) (result terminal.ScriptResult, err error) {
	if s.instrumented() {
		sc = sc.Clone()
	}
	ctx, done, err := s.acquire(ctx, OpScript, false)
	if err != nil {
		return terminal.ScriptResult{}, err
	}
	defer func() { done(err) }()

	write := slices.ContainsFunc(sc.Steps, func(st terminal.ScriptStep) bool {
		return len(st.Until) > 0 || len(terminal.Placeholders(st.Send)) > 0 ||
			s.changesCommand(terminal.Command{Text: st.Send, Mode: st.Mode, Rules: st.Rules, Allow: st.Allow})
	})
	if err := s.allowed(ctx, write); err != nil {
		return terminal.ScriptResult{}, err
	}
	if err := s.checkCandidateScript(sc); err != nil {
		return terminal.ScriptResult{}, err
	}
	plan, err := sc.Compile()
	if err != nil {
		return terminal.ScriptResult{}, failure.Wrap(failure.CodeInvalid, "connector: script", err)
	}
	if err := plan.ValidateCommands(s.validateRaw); err != nil {
		return terminal.ScriptResult{}, err
	}
	if err := s.t.ValidateScriptPlan(plan); err != nil {
		return terminal.ScriptResult{Name: sc.Name, Vars: maps.Clone(sc.Vars)}, err
	}
	res := terminal.ScriptResult{Name: sc.Name}
	err = s.op(ctx, OpScript, nil, write, func(ctx context.Context) error {
		if err := s.reviewChecks(ctx, plan); err != nil {
			return err
		}
		var err error
		res, err = s.t.RunScriptPlan(ctx, plan)
		current(ctx).failedSteps = res.Failed
		return s.leave(ctx, err)
	})
	return res, err
}
