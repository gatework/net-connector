// Package fortinet implements the FortiGate FortiOS platform.
package fortinet

import (
	"regexp"
	"time"

	"github.com/gatework/net-connector/driver"
	"github.com/gatework/net-connector/terminal"
	"github.com/gatework/net-connector/vendors/internal/family"
)

type (
	platform   = family.Platform
	configRead = family.ConfigRead
	detection  = family.Detection
)

// FortiOS is a FortiGate. FortiOS saves changes when a "config" block
// ends, so it declares no Saver.
type FortiOS struct {
	platform
	configRead
	detection
}

var _ driver.ConfigReader = FortiOS{}

// Grammar is the FortiOS dialect: "FGT #", "FGT (vdom) #", "FGT (interface) #".
func Grammar() terminal.Grammar {
	g := family.Grammar([]terminal.Prompt{
		{Mode: terminal.ModeConfigSub, Expr: terminal.Host + `[ \t]+\((?P<ctx>[^)\r\n]+)\)[ \t]*[#$]`},
		{Mode: terminal.ModePrivileged, Expr: terminal.Host + `[ \t]*[#$]`},
	}, []terminal.Signature{
		terminal.Sig(terminal.ReasonInvalidInput, `(?i)^\s*(?:command parse error|Unknown action|Unknown command)`),
		terminal.Sig(terminal.ReasonCommandFailed, `(?i)^\s*Command fail\.`),
		terminal.Sig(terminal.ReasonPermission, `(?i)^\s*(?:Permission denied|Access denied|Sorry, you have no permission)`),
	})
	g.Login.Banner = append(g.Login.Banner, terminal.Rule{Name: "press_any_key", Pattern: `(?i)Press any key to continue[^\r\n]*`, Reply: terminal.Key(" ")},
		terminal.Rule{Name: "accept_disclaimer", Pattern: `(?i)\(Press 'a' to accept\)\s*:?`, Reply: terminal.Key("a")})
	g.Logout = "exit"
	return g
}

// New returns the FortiOS platform.
func New() FortiOS {
	return FortiOS{
		platform: family.NewPlatform(
			driver.MustNewBase("fortinet", Grammar()),
			driver.Matcher{Any: []driver.Matcher{
				{Vendor: regexp.MustCompile(`\bfortigate\b`)},
				{Vendor: regexp.MustCompile(`\bfortinet\b`), OS: regexp.MustCompile(`^fortios$`)},
				{Vendor: regexp.MustCompile(`\bfortinet\b`), Model: regexp.MustCompile(`^(?:fortigate|fgt)\s*\d`)},
			}},
			family.Reads{Verbs: driver.Verbs{"get", "show"}},
		),
		configRead: family.ReadCommand(family.Command("show full-configuration", 10*time.Minute), ""),
		detection:  family.Detect("get system status", regexp.MustCompile(`(?m)^Version:\s*Forti`)),
	}
}
