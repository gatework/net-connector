// Package radware implements the Radware Alteon platform.
package radware

import (
	"regexp"
	"strings"

	"github.com/gatework/net-connector/driver"
	"github.com/gatework/net-connector/terminal"
	"github.com/gatework/net-connector/vendors/internal/family"
)

type (
	platform   = family.Platform
	configRead = family.ConfigRead
)

// Alteon is a Radware Alteon load balancer.
type Alteon struct {
	platform
	configRead
}

var (
	_ driver.ConfigReader   = Alteon{}
	_ driver.LoginInspector = Alteon{}
	_ driver.ReadOnly       = Alteon{}
)

// TablePagerPattern identifies the terminal question between long Alteon tables.
const TablePagerPattern = `(?im)^[ \t]*(?:\x1b\[[0-9;]*m)*Press q to quit, any other key to continue(?:\x1b\[[0-9;]*m)*`

// Grammar is the Alteon menu dialect: ">> Main#", no hostname.
func Grammar() terminal.Grammar {
	g := family.Grammar([]terminal.Prompt{
		{Mode: terminal.ModePrivileged, Expr: `>> [^\r\n#]*#`},
	}, []terminal.Signature{
		terminal.Sig(terminal.ReasonInvalidInput, `(?i)^\s*(?:Unknown|Invalid) command`),
		terminal.Sig(terminal.ReasonCommandFailed, `(?i)^\s*Error`),
	})
	g.Pager = append(g.Pager, terminal.Rule{Name: "alteon_table", Pattern: TablePagerPattern, Reply: terminal.Key(" "), Limit: -1})
	g.Login.Banner = append(g.Login.Banner, terminal.Rule{Name: "confirm_note", Pattern: `(?i)Confirm seeing above note \[y\]:`, Reply: terminal.Answer("y")})
	g.Rules = []terminal.Rule{
		{Name: "no_private_keys", Pattern: `(?i)Display private keys\? \[y/n\]:`, Reply: terminal.Answer("n")},
		{Name: "confirm_note", Pattern: `(?i)Confirm seeing above note \[y\]:`, Reply: terminal.Answer("y")},
	}
	return g
}

const configQuery = "/cfg/dump"

// New returns the Alteon platform.
func New() Alteon {
	return Alteon{
		platform: family.NewPlatform(
			driver.MustNewBase("radware", Grammar()),
			driver.Matcher{Vendor: regexp.MustCompile(`\bradware\b`)},
			menuQueries(),
		),
		configRead: family.Read(configQuery, family.TrailerAlteon),
	}
}

// A menu prefix alone cannot establish that a command only reads.
func menuQueries() family.Reads {
	return family.Reads{
		Exact: []string{
			configQuery,
			"/info/link", "/info/port", "/info/transceiver",
			"/info/l2/trunk", "/info/l2/fdb", "/info/l2/fdb/dump",
			"/info/l3/ip", "/info/l3/ha", "/info/l3/route/dump",
			"/info/l3/arp", "/info/l3/arp/dump", "/info/l3/bgp", "/info/l3/bgp/summary",
			"/info/l3/ospf", "/info/l3/ospf/nbr",
			"/info/sys/general", "/info/sys/temp", "/info/sys/fan", "/info/sys/ps",
			"/info/sys/log", "/info/sys/time", "/stats/sys/ntp",
			"/stats/mp/cpu", "/stats/sp", "/stats/sp/allcpu", "/stats/sp/allmem",
		},
		Pattern: regexp.MustCompile(`^/stats/port [1-9][0-9]*/if$`),
	}
}

var haState = regexp.MustCompile(`(?im)^[ \t]*HA[ \t]+State:[ \t]*([^\r\n]*)`)

// AfterLogin reads the HA state from the banner. Only an active member
// or a standalone device can be changed.
func (Alteon) AfterLogin(banner, _ string) (driver.LoginState, error) {
	states := haState.FindAllStringSubmatch(banner, 2)
	switch len(states) {
	case 0:
		return driver.LoginState{Writable: true}, nil
	case 2:
		// Multiple declarations cannot establish a single active role.
		return driver.LoginState{Role: "unknown"}, nil
	}
	name := strings.ToLower(strings.TrimSpace(states[0][1]))
	switch name {
	case "active", "master":
		return driver.LoginState{Role: name, Writable: true}, nil
	case "standby", "backup", "passive":
		return driver.LoginState{Role: name}, nil
	default:
		return driver.LoginState{Role: "unknown"}, nil
	}
}
