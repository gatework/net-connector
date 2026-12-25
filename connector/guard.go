package connector

import (
	"context"
	"strings"

	"github.com/gatework/net-connector/driver"
	"github.com/gatework/net-connector/terminal"
	"github.com/gatework/netops/failure"
)

// checkIdentity compares the prompt's hostname with the inventory name.
// Prompts may truncate long hostnames, so a prompt host that is a prefix
// of the name matches.
func (s *Session) checkIdentity(ctx context.Context, p IdentityPolicy) {
	host, name := strings.ToLower(s.t.Host()), strings.ToLower(s.dev.Name)
	if p == IdentityOff || host == "" || name == "" || strings.HasPrefix(name, host) {
		return
	}
	s.log.WarnContext(ctx, "connector: device hostname differs from inventory", "platform", s.drv.Platform())
	s.identityMismatch = p == IdentityEnforce
}

// guardWrite refuses changes on a non-writable HA member or when the
// device identity disagrees with the inventory.
func (s *Session) guardWrite(op string) error {
	if state := s.State(); !state.Writable {
		// A role may come straight from the device prompt. Only stable
		// role names may reach errors, hooks or logs.
		role := state.Role
		switch role {
		case "backup", "fault", "passive", "standby", "suspended", "non-functional":
		default:
			role = "unknown"
		}
		return failure.New(failure.CodeUnsupported, op).Because("ha_" + role)
	}
	if s.identityMismatch {
		return failure.New(failure.CodeDrifted, "connector: identity").Because("identity_mismatch")
	}
	return nil
}

// changesCommand reports whether a command needs permission to write.
func (s *Session) changesCommand(cmd terminal.Command) bool {
	return s.t.ModeConfiguring(cmd.Mode) || len(cmd.Rules) > 0 ||
		cmd.Allow != terminal.RiskRoutine || !ReadOnly(s.drv, cmd.Text)
}

// requireRead rejects unknown commands even on writable devices.
func (s *Session) requireRead(command string) error {
	if err := (terminal.Command{Text: command}).Validate(); err != nil {
		return failure.Wrap(failure.CodeInvalid, "connector: read", err)
	}
	if ReadOnly(s.drv, command) {
		return nil
	}
	if err := s.guardWrite("connector: read"); err != nil {
		return err
	}
	return failure.New(failure.CodeUnsupported, "connector: read").Because("not_read_only")
}

func (s *Session) refreshRole(ctx context.Context) {
	if s.inspector == nil {
		return
	}
	next, observed := s.inspector.InspectPrompt(s.t.Prompt())
	if observed {
		s.updateRole(ctx, next)
	}
}

func (s *Session) updateRole(ctx context.Context, next driver.LoginState) {
	prev := s.State()
	// A later role-less prompt supplies no evidence against an earlier role.
	if next.Role == "" && next.Writable && prev.Role != "" {
		return
	}
	next.Writable = next.Writable && prev.Writable
	if prev == next {
		return
	}
	s.state.Store(&next)
	s.emit(ctx, Event{Kind: RoleChanged, Role: safeRole(next.Role), Writable: next.Writable && !s.identityMismatch})
}

func safeRole(role string) string {
	switch role {
	case "", "master", "primary", "active", "active-primary", "active-secondary", "standalone", "backup", "fault", "passive", "standby", "suspended", "non-functional":
		return role
	default:
		return "unknown"
	}
}

func (s *Session) instrumented() bool {
	return s.life.observe != nil || len(s.life.policies) > 0
}
