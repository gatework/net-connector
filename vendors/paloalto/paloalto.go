// Package paloalto implements the PAN-OS platform ("palo_alto").
package paloalto

import (
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/gatework/net-connector/driver"
	"github.com/gatework/net-connector/terminal"
	"github.com/gatework/net-connector/vendors/internal/family"
)

type (
	platform  = family.Platform
	detection = family.Detection
)

// PANOS is a PAN-OS firewall.
type PANOS struct {
	platform
	detection
}

var (
	_ driver.Committer       = PANOS{}
	_ driver.CandidatePolicy = PANOS{}
	_ driver.SharedLocker    = PANOS{}
	_ driver.ConfigReader    = PANOS{}
	_ driver.LoginInspector  = PANOS{}
	_ driver.PromptInspector = PANOS{}
)

// configTimeout bounds "show" of a large rule base.
const configTimeout = 10 * time.Minute

const roleMarker = `\((?P<role>[^()\r\n]*)\)`
const role = `(?:` + roleMarker + `)?`

// Grammar is the PAN-OS dialect: "admin@fw(active)>" and "#".
func Grammar() terminal.Grammar {
	g := family.Grammar([]terminal.Prompt{
		{Mode: terminal.ModePrivileged, Expr: `[^\s@]+@` + terminal.Host + role + `>`},
		{Mode: terminal.ModeConfig, Expr: `[^\s@]+@` + terminal.Host + role + `#`},
	}, []terminal.Signature{
		terminal.Sig(terminal.ReasonInvalidInput, `(?i)^\s*(?:Invalid syntax|Unknown command)`),
		terminal.Sig(terminal.ReasonCommandFailed, `(?i)^\s*(?:Server error|Command failed)`),
	})
	g.Login.Banner = append(g.Login.Banner, terminal.Rule{
		Name: "acknowledge_banner", Pattern: `(?is)(?:acknowledge|accept).*(?:yes/no|\[y/n\]|enter\s+yes)[^\r\n]*`, Reply: terminal.Answer("yes"),
	})
	g.Config = terminal.ConfigMode{Enter: "configure", Leave: "exit"}
	g.Logout = "exit"
	g.Preparation = []string{"set cli pager off"}
	g.Rules = []terminal.Rule{
		{Name: "exit_uncommitted", Pattern: `(?i)Exit with uncommitted changes\?\s*\(y(?:es)?(?:\s+or\s+|/)n(?:o)?\)`, Reply: terminal.Answer("y")},
	}
	return g
}

// New returns the PAN-OS platform.
func New() PANOS {
	return PANOS{
		platform: family.NewPlatform(
			driver.MustNewBase("palo_alto", Grammar()),
			driver.Matcher{Vendor: regexp.MustCompile(`palo\s*alto|paloalto`)},
			family.Reads{Verbs: driver.Verbs{"show", "ping", "traceroute"}},
		),
		detection: family.Detect("show system info", regexp.MustCompile(`(?m)^model:\s*PA-|^sw-version:\s*\d`)),
	}
}

var roleRe = regexp.MustCompile(roleMarker + `[>#][ \t]*$`)

// AfterLogin treats an unmarked initial prompt as a standalone firewall.
func (p PANOS) AfterLogin(_, prompt string) (driver.LoginState, error) {
	if state, ok := p.InspectPrompt(prompt); ok {
		return state, nil
	}
	return driver.LoginState{Writable: true}, nil
}

// InspectPrompt recognizes HA roles in operational and configuration prompts.
func (PANOS) InspectPrompt(prompt string) (driver.LoginState, bool) {
	m := roleRe.FindStringSubmatch(prompt)
	if m == nil {
		return driver.LoginState{}, false
	}
	name := strings.ToLower(m[1])
	switch name {
	case "active", "active-primary", "active-secondary":
		return driver.LoginState{Role: name, Writable: true}, true
	case "passive", "standby", "suspended", "non-functional":
		return driver.LoginState{Role: name}, true
	default:
		return driver.LoginState{Role: "unknown"}, true
	}
}

// CommitProcedure loads body in configuration mode and commits. PAN-OS
// has no confirmed commit; the candidate outlives the session.
func (p PANOS) CommitProcedure(body []string, o driver.CommitOptions) (terminal.Procedure, error) {
	if err := p.CandidateRules().Validate(body); err != nil {
		return terminal.Procedure{}, err
	}
	if o.Confirm != 0 {
		return terminal.Procedure{}, fmt.Errorf("%w: PAN-OS commit needs a body and has no confirmed commit", driver.ErrUnsupported)
	}
	steps := []terminal.Command{{Text: "configure", Mode: terminal.ModePrivileged, RequireMode: terminal.ModePrivileged, ExpectMode: terminal.ModeConfig}}
	for _, l := range body {
		steps = append(steps, terminal.Command{Text: l, Mode: terminal.ModeConfig, RequireMode: terminal.ModeConfig, ExpectMode: terminal.ModeConfig})
	}
	commit := "commit"
	if o.Comment != "" {
		if strings.ContainsAny(o.Comment, "\"\\") {
			return terminal.Procedure{}, fmt.Errorf("%w: commit comment", driver.ErrUnsupported)
		}
		commit += ` description "` + o.Comment + `"`
	}
	commitStep := len(steps)
	steps = append(steps, terminal.Command{Text: commit, Timeout: 10 * time.Minute, RequireMode: terminal.ModeConfig, ExpectMode: terminal.ModeConfig}, terminal.Command{Text: "exit", RequireMode: terminal.ModeConfig, ExpectMode: terminal.ModePrivileged})
	return terminal.Procedure{
		Name:  "commit",
		Steps: steps,
		Evidence: map[int]terminal.StepEvidence{
			commitStep: {
				Success: []terminal.Signature{terminal.Sig("commit_ok", `(?im)^[ \t]*Configuration committed successfully[ \t]*$`)},
				Failure: []terminal.Signature{terminal.Sig("commit_failed", `(?im)^[ \t]*(?:commit failed|Commit job \d+ [^\r\n]*fail|Validation Error)\b`)},
			},
		},
	}, nil
}
