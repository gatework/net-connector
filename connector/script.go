package connector

import (
	"context"
	"maps"

	"github.com/gatework/net-connector/terminal"
	"github.com/gatework/netops/v2/failure"
)

// PreflightScript validates all steps and reviews known commands against
// the current session without entering a mode or writing any bytes.
// Captures, actual modes and send policies are checked during RunScript.
// A successful review neither reserves the session nor authorizes a send.
func (s *Session) PreflightScript(ctx context.Context, sc terminal.Script) error {
	_, err := s.script(ctx, sc, OpPreflight)
	return err
}

// RunScript runs an interactive script. Configuring modes, custom replies,
// continued dialogues, templates and commands the platform cannot classify
// as read-only require a writable session.
func (s *Session) RunScript(ctx context.Context, sc terminal.Script) (terminal.ScriptResult, error) {
	return s.script(ctx, sc, OpScript)
}

func (s *Session) script(ctx context.Context, sc terminal.Script, kind OpKind) (result terminal.ScriptResult, err error) {
	sc = sc.Clone()
	ctx, done, err := s.acquire(ctx, kind, false)
	if err != nil {
		return terminal.ScriptResult{}, err
	}
	defer func() { done(err) }()

	write, control := s.scriptIntent(sc)
	if err := s.allowed(ctx, write); err != nil {
		return terminal.ScriptResult{}, err
	}
	if s.candidatePlatform && control {
		return terminal.ScriptResult{}, candidateControl()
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
	result.Name = sc.Name
	err = s.op(ctx, kind, nil, write, func(ctx context.Context) error {
		if kind == OpPreflight {
			ctx = reviewContext(ctx, OpScript, write)
			if err := s.check(ctx, Check{Phase: CheckOperation}); err != nil {
				return err
			}
		}
		if err := s.reviewChecks(ctx, plan); err != nil || kind == OpPreflight {
			return err
		}
		var err error
		result, err = s.t.RunScriptPlan(ctx, plan)
		current(ctx).failedSteps = result.Failed
		return s.leave(ctx, err)
	})
	return result, err
}

// Templates require write admission. Even after finding one, look for
// explicit dialogue controls elsewhere before allowing a candidate read.
func (s *Session) scriptIntent(sc terminal.Script) (write, control bool) {
	for _, st := range sc.Steps {
		cmd := terminal.Command{Mode: st.Mode, RequireMode: st.RequireMode, ExpectMode: st.ExpectMode, Rules: st.Rules, Allow: st.Allow}
		if len(st.Until) > 0 || s.controlsDialogue(cmd) {
			return true, true
		}
		write = write || terminal.HasPlaceholders(st.Send) || !ReadOnly(s.drv, st.Send)
	}
	return write, false
}
