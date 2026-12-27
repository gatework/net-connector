package connector

import (
	"context"
	"slices"

	"github.com/gatework/net-connector/driver"
	"github.com/gatework/net-connector/terminal"
	"github.com/gatework/netops/v2/failure"
)

func (s *Session) hasCandidate() bool {
	if _, ok := driver.As[driver.CandidatePolicy](s.drv); ok {
		return true
	}
	if _, ok := driver.As[driver.Committer](s.drv); ok {
		return true
	}
	if _, ok := driver.As[driver.Candidate](s.drv); ok {
		return true
	}
	_, ok := driver.As[driver.Confirmer](s.drv)
	return ok
}

// Candidate platforms use dedicated procedures for edits, locks and control
// commands. In particular a raw command must not navigate into a candidate.
func (s *Session) validateRaw(cmd terminal.Command) error {
	if s.candidatePlatform && s.changesCommand(cmd) {
		return candidateControl()
	}
	return nil
}

func candidateControl() error {
	return failure.New(failure.CodeUnsupported, "connector: candidate").Because("candidate_control")
}

func (s *Session) checkRaw(ctx context.Context, cmd terminal.Command) error {
	if kind := current(ctx).kind; kind == OpWrite || kind == OpCommand || kind == OpScript {
		return s.validateRaw(cmd)
	}
	return nil
}

// A continuation after Until is a protocol answer and has no business
// command policy. Do not allow it to carry candidate controls.
func (s *Session) checkCandidateScript(sc terminal.Script) error {
	if s.candidatePlatform && slices.ContainsFunc(sc.Steps, func(st terminal.ScriptStep) bool { return len(st.Until) > 0 }) {
		return candidateControl()
	}
	return nil
}

func (s *Session) checkCommitBody(body []string) error {
	return s.checkEdits(body, false)
}

func (s *Session) checkEdits(body []string, shared bool) error {
	policy, ok := driver.As[driver.CandidatePolicy](s.drv)
	if !ok {
		return candidateControl()
	}
	rules := policy.CandidateRules()
	if rules.Shared != shared {
		return failure.New(failure.CodeUnsupported, "connector: candidate").Because("candidate_isolation")
	}
	if err := rules.Validate(body); err != nil {
		return failure.Wrap(failure.CodeInvalid, "connector: candidate", err).Because("candidate_edit")
	}
	return nil
}
