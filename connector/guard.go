package connector

import (
	"context"
	"strings"

	"github.com/gatework/net-connector/driver"
	"github.com/gatework/net-connector/terminal"
	"github.com/gatework/netops/v2/cache"
	"github.com/gatework/netops/v2/failure"
)

// A prefix alone cannot distinguish leaf1 from leaf10. A documented
// prompt limit needs independent evidence on the same authenticated link.
func (s *Session) matchesIdentity() bool {
	host, name := s.t.Host(), s.dev.Name
	if host == "" || name == "" {
		return false
	}
	if strings.EqualFold(host, name) {
		return true
	}
	rule, ok := driver.As[driver.PromptTruncation](s.drv)
	if !ok {
		return false
	}
	width, signature := rule.PromptTruncation()
	if width != len(host) || len(name) <= width || !strings.EqualFold(name[:width], host) || signature == nil {
		return false
	}
	index := signature.SubexpIndex("host")
	if index < 1 {
		return false
	}
	matches := signature.FindAllStringSubmatch(s.t.Banner(), 2)
	return len(matches) == 1 && strings.EqualFold(matches[0][index], name)
}

func (s *Session) checkIdentity(ctx context.Context, suppressWarning bool) {
	switch {
	case s.t.Host() == "" || s.dev.Name == "":
		s.identity = cache.IdentityUnavailable
	case s.matchesIdentity():
		s.identity = cache.IdentityMatched
		return
	default:
		s.identity = cache.IdentityMismatch
	}
	if !suppressWarning {
		s.log.WarnContext(ctx, "connector: device hostname unconfirmed", "identity", string(s.identity))
	}
}

// writeEligible combines the observed HA role and the authenticated
// hostname. Command policies and authorization must still pass at send time.
func (s *Session) writeEligible() bool {
	return s.State().Writable && s.identity == cache.IdentityMatched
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
	if s.identity != cache.IdentityMatched {
		return failure.New(failure.CodeDrifted, "connector: identity").Because("identity_mismatch")
	}
	return nil
}

// changesCommand reports whether a command needs permission to write.
func (s *Session) changesCommand(cmd terminal.Command) bool {
	return s.controlsDialogue(cmd) || !ReadOnly(s.drv, cmd.Text)
}

// Navigation, mode assertions and explicit replies are known even when
// the command text depends on a later device response.
func (s *Session) controlsDialogue(cmd terminal.Command) bool {
	for _, mode := range [...]terminal.Mode{cmd.Mode, cmd.RequireMode, cmd.ExpectMode} {
		if mode == terminal.ModeConfigSub || mode != terminal.ModeAny && s.t.ModeConfiguring(mode) {
			return true
		}
	}
	return len(cmd.Rules) > 0 || cmd.Allow != terminal.RiskRoutine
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

// The policy already ran. Re-evaluate only built-in guards on the newly
// observed role and do not interrupt read-only or logout traffic.
func (s *Session) recheckRole(ctx context.Context) error {
	if op := current(ctx); op != nil && op.write {
		return s.allowed(ctx, true)
	}
	return nil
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
	s.emit(ctx, Event{Kind: RoleChanged, Role: safeRole(next.Role), Writable: next.Writable && s.identity == cache.IdentityMatched})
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
