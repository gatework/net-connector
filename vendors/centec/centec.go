// Package centec implements the Centec CNOS platform.
package centec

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

// CNOS is a Centec switch with an IOS-like CLI.
type CNOS struct {
	platform
	configRead
	detection
}

var (
	_ driver.Saver        = CNOS{}
	_ driver.ConfigReader = CNOS{}
)

// Grammar is the CNOS dialect.
func Grammar() terminal.Grammar {
	g := family.Grammar(family.IOS(), append(family.CaretErrors(),
		terminal.Sig(terminal.ReasonInvalidInput, `(?i)^\s*%\s*(?:Syntax error|Unknown|Error)\b`)))
	g.Privilege = family.Enable()
	g.Config = terminal.ConfigMode{Enter: "configure terminal", Leave: "end"}
	g.Logout = "exit"
	g.Preparation = []string{"terminal length 0"}
	return g
}

// New returns the CNOS platform.
func New() CNOS {
	return CNOS{
		platform: family.NewPlatform(
			driver.MustNewBase("centec", Grammar()),
			driver.Matcher{Vendor: regexp.MustCompile(`\bcentec\b`)},
			family.Reads{Verbs: driver.Verbs{"show", "ping", "traceroute"}},
		),
		configRead: family.Read("show running-config", ""),
		detection:  family.Detect("show version", regexp.MustCompile(`Centec Networks|\bCNOS\b`)),
	}
}

// SaveProcedure copies running to startup and requires "[OK]".
func (CNOS) SaveProcedure() terminal.Procedure {
	return terminal.Procedure{
		Name:    "save",
		Steps:   []terminal.Command{family.Command("copy running-config startup-config", 5*time.Minute)},
		Success: []terminal.Signature{terminal.Sig("save_ok", `(?im)^\s*(?:\[OK\]|Copy complete\.?)\s*$`)},
		Failure: family.SaveFailed(),
	}
}
