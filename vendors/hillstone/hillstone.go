// Package hillstone implements the Hillstone StoneOS platform.
package hillstone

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

// StoneOS is a Hillstone firewall.
type StoneOS struct {
	platform
	configRead
	detection
}

var (
	_ driver.Saver           = StoneOS{}
	_ driver.ConfigReader    = StoneOS{}
	_ driver.LoginInspector  = StoneOS{}
	_ driver.PromptInspector = StoneOS{}
)

const (
	// M, B and F identify master, backup and fault. Capture other literal
	// markers too so that unknown roles cannot be treated as standalone.
	roleMarker = `\((?P<role>[^()\r\n]*)\)`
	role       = `(?:` + roleMarker + `)?`
	config     = `\(config\)#`
	configSub  = `\(config-[^()\r\n]+\)#`
	configMode = `(?:` + config + `|` + configSub + `)`
)

// Grammar is the StoneOS dialect.
func Grammar() terminal.Grammar {
	g := family.Grammar([]terminal.Prompt{
		{Mode: terminal.ModeConfigSub, Expr: terminal.Host + role + configSub},
		{Mode: terminal.ModeConfig, Expr: terminal.Host + role + config},
		{Mode: terminal.ModePrivileged, Expr: terminal.Host + role + `#`},
		{Mode: terminal.ModeUser, Expr: terminal.Host + role + `[>$]`},
	}, append(family.CaretErrors(),
		terminal.Sig(terminal.ReasonInvalidInput, `^\s*\^-+`),
		terminal.Sig(terminal.ReasonInvalidInput, `(?i)^\s*(?:Unknown|Invalid) command`),
		terminal.Sig(terminal.ReasonCommandFailed, `(?i)^\s*Error:`)))
	g.Config = terminal.ConfigMode{Enter: "configure", Leave: "end"}
	g.Logout = "exit"
	g.Preparation = []string{"terminal length 0"}
	return g
}

// New returns the StoneOS platform.
func New() StoneOS {
	return StoneOS{
		platform: family.NewPlatform(
			driver.MustNewBase("hillstone", Grammar()),
			driver.Matcher{Vendor: regexp.MustCompile(`\bhillstone\b`)},
			family.Reads{Verbs: driver.Verbs{"show", "ping", "traceroute"}},
		),
		configRead: family.Read("show configuration running", family.TrailerStoneOS),
		detection:  family.Detect("show version", regexp.MustCompile(`Hillstone Networks|\bStoneOS\b`)),
	}
}

// SaveProcedure saves every configuration and requires the completion
// message.
func (StoneOS) SaveProcedure() terminal.Procedure {
	return terminal.Procedure{
		Name: "save",
		Steps: []terminal.Command{{Text: "save all", Timeout: 5 * time.Minute, Rules: []terminal.Rule{
			{Name: "save_confirm", Pattern: `(?i)save (?:configuration|all)[^\r\n]*\[y\]/n\s*:?`, Reply: terminal.Answer("y")},
		}}},
		Success: []terminal.Signature{terminal.Sig("save_ok", `(?im)^\s*Saving configuration is finished\.?\s*$`)},
		Failure: family.SaveFailed(),
	}
}

// A bare configuration suffix takes precedence over the generic marker at
// the same position. With two suffixes the earlier HA marker wins.
var roleRe = regexp.MustCompile(`(?:(` + configMode + `)|` + roleMarker + `(?:` + configMode + `|[#>$]))[ \t]*$`)

// AfterLogin treats an unmarked initial prompt as a standalone firewall.
func (p StoneOS) AfterLogin(_, prompt string) (driver.LoginState, error) {
	if state, ok := p.InspectPrompt(prompt); ok {
		return state, nil
	}
	return driver.LoginState{Writable: true}, nil
}

// InspectPrompt distinguishes an HA marker from a configuration mode suffix.
// An unfamiliar marker blocks writes, even before entering a configuration mode.
func (StoneOS) InspectPrompt(prompt string) (driver.LoginState, bool) {
	m := roleRe.FindStringSubmatch(prompt)
	if m == nil || m[1] != "" {
		return driver.LoginState{}, false
	}
	switch m[2] {
	case "M":
		return driver.LoginState{Role: "master", Writable: true}, true
	case "B":
		return driver.LoginState{Role: "backup"}, true
	case "F":
		return driver.LoginState{Role: "fault"}, true
	default:
		return driver.LoginState{Role: "unknown"}, true
	}
}
