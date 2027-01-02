// Package cisco implements the Cisco IOS/IOS-XE ("cisco_ios") and NX-OS
// ("cisco_nxos") platforms.
package cisco

import (
	"cmp"
	"regexp"
	"strings"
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

// IOS is an IOS or IOS-XE device.
type IOS struct {
	platform
	configRead
	detection
}

// NXOS is an NX-OS switch.
type NXOS struct {
	platform
	configRead
	detection
}

var (
	_ driver.Saver        = IOS{}
	_ driver.ConfigReader = IOS{}
	_ driver.Exporter     = IOS{}
	_ driver.Saver        = NXOS{}
	_ driver.Checkpointer = NXOS{}
	_ driver.Exporter     = NXOS{}
)

var cisco = regexp.MustCompile(`\bcisco\b`)

func grammar() terminal.Grammar {
	g := family.Grammar(family.IOS(), family.CaretErrors())
	g.Privilege = family.Enable()
	g.Config = terminal.ConfigMode{Enter: "configure terminal", Leave: "end"}
	g.Logout = "exit"
	g.Preparation = []string{"terminal length 0", "terminal width 511"}
	g.Rules = []terminal.Rule{
		{Name: "destination_filename", Pattern: `(?i)Destination filename \[[^\]]*\]\?`, Reply: terminal.Enter()},
		{Name: "proceed_with_copy", Pattern: `(?i)Proceed with copy\? \[confirm\]`, Reply: terminal.Enter()},
		{Name: "overwrite", Pattern: `(?i)Do you want to overwrite\? \[yes/no\]`, Reply: terminal.Answer("yes")},
		{Name: "confirm", Pattern: `(?i)\[confirm\]`, Reply: terminal.Enter(), Risk: terminal.RiskDisruptive},
	}
	return g
}

// NewIOS returns the IOS platform.
func NewIOS() IOS {
	return IOS{
		platform: family.NewPlatform(
			driver.MustNewBase("cisco_ios", grammar()),
			driver.Matcher{Vendor: cisco, OS: regexp.MustCompile(`\bios\b|\bios\s*xe\b`)},
			family.Reads{Verbs: driver.Verbs{"show", "dir", "ping", "traceroute"}},
		),
		configRead: family.Read("show running-config", family.TrailerIOS, preamble...),
		// Not "Cisco IOS XR Software": XR is its own platform.
		detection: family.Detect("show version", regexp.MustCompile(`Cisco IOS(?: XE)? Software|\bIOS-XE Software`)),
	}
}

// NewNXOS returns the NX-OS platform.
func NewNXOS() NXOS {
	g := grammar()
	g.Errors = append(g.Errors, terminal.Sig(terminal.ReasonInvalidInput, `(?i)^\s*%?\s*(?:Invalid|Ambiguous|Incomplete) command(?: \([^)]*\))? at '\^' marker`),
		terminal.Sig(terminal.ReasonInvalidInput, `(?i)^\s*syntax error`))
	return NXOS{
		platform: family.NewPlatform(
			driver.MustNewBase("cisco_nxos", g),
			driver.Matcher{Any: []driver.Matcher{
				{Vendor: cisco, OS: regexp.MustCompile(`nx\s*os|nexus`)},
				{Vendor: cisco, Model: regexp.MustCompile(`\bnexus\b|\bn\s*[3579]k\b`)},
			}},
			family.Reads{Verbs: driver.Verbs{"show", "dir", "ping", "traceroute"}},
		),
		configRead: family.Read("show running-config", "", preamble...),
		detection:  family.Detect("show version", regexp.MustCompile(`Cisco Nexus Operating System|\bNX-OS\b`)),
	}
}

var preamble = []*regexp.Regexp{
	regexp.MustCompile(`^Building configuration`),
	regexp.MustCompile(`^Current configuration\s*:`),
	regexp.MustCompile(`^!Command: show running-config`),
	regexp.MustCompile(`^!(?:Running configuration last done at|Time):`),
}

func save() terminal.Procedure {
	return terminal.Procedure{
		Name:    "save",
		Steps:   []terminal.Command{family.Command("copy running-config startup-config", 5*time.Minute)},
		Success: []terminal.Signature{terminal.Sig("save_ok", `(?im)^\s*(?:\[OK\]|Copy complete\.?)\s*$`)},
		Failure: family.SaveFailed(),
	}
}

// SaveProcedure copies running to startup and requires "[OK]".
func (IOS) SaveProcedure() terminal.Procedure { return save() }

// SaveProcedure copies running to startup and requires "Copy complete".
func (NXOS) SaveProcedure() terminal.Procedure { return save() }

// ExportProcedure answers the interactive "copy running-config tftp:".
func (IOS) ExportProcedure(e driver.Export) (terminal.Procedure, error) {
	if !e.TFTP() {
		return terminal.Procedure{}, driver.ErrUnsupported
	}
	if err := family.ValidateExport(e); err != nil {
		return terminal.Procedure{}, err
	}
	cmd := terminal.Command{Text: "copy running-config tftp:", Timeout: cmp.Or(e.Timeout, 3*time.Minute), Rules: []terminal.Rule{
		{Name: "remote_host", Pattern: `(?i)Address or name of remote host \[[^\]]*\]\?`, Reply: terminal.Answer(e.Server)},
		{Name: "destination_filename", Pattern: `(?i)Destination filename \[[^\]]*\]\?`, Reply: terminal.Answer(e.File)},
	}}
	// Prefer the byte count over an accompanying generic success message.
	ok := family.UploadProof(`(?im)^[ \t]*\[OK - 0*(?P<bytes>[1-9][0-9]*) bytes\][ \t]*$`)
	return terminal.Procedure{
		Name: "export", Steps: []terminal.Command{cmd},
		Success: append([]terminal.Signature{ok}, family.FileSent()...),
		Failure: append(family.FileFailed(), terminal.Sig("transfer_failed", `(?im)^[ \t]*\[OK - 0+ bytes\][ \t]*$`)),
	}, nil
}

// ExportProcedure copies the running configuration to a TFTP URL in the
// management VRF unless another is given.
func (NXOS) ExportProcedure(e driver.Export) (terminal.Procedure, error) {
	if !e.TFTP() {
		return terminal.Procedure{}, driver.ErrUnsupported
	}
	vrf := cmp.Or(e.VRF, "management")
	if err := family.ValidateExport(e, vrf); err != nil {
		return terminal.Procedure{}, err
	}
	cmd := "copy running-config tftp://" + e.Server + "/" + strings.TrimPrefix(e.File, "/") + " vrf " + vrf
	return terminal.Procedure{
		Name:  "export",
		Steps: []terminal.Command{{Text: cmd, Timeout: cmp.Or(e.Timeout, 3*time.Minute)}},
		Success: append(family.FileSent(),
			terminal.Sig("file_sent", `(?im)^[ \t]*TFTP put operation was successful[.!]?[ \t]*$`),
			terminal.Sig("file_sent", `(?im)^[ \t]*Copy complete\.?[ \t]*$`)),
		Failure: append(family.FileFailed(), terminal.Sig("transfer_failed", `(?im)^[ \t]*TFTP put operation (?:failed|was unsuccessful|completed with errors)\b`)),
	}, nil
}

// CheckpointProcedure records a named checkpoint. The confirmation follows
// the fabric NX-OS evidence: "Done".
func (NXOS) CheckpointProcedure(name string) (terminal.Procedure, error) {
	if !family.Token(name) {
		return terminal.Procedure{}, driver.ErrUnsupported
	}
	return terminal.Procedure{
		Name:    "checkpoint",
		Steps:   []terminal.Command{family.Command("checkpoint "+name, 5*time.Minute)},
		Success: []terminal.Signature{terminal.Sig("checkpoint_ok", `(?im)^[ \t]*\.*[ \t]*Done\.?[ \t]*$`)},
		Failure: []terminal.Signature{terminal.Sig("checkpoint_failed", `(?im)^[ \t]*(?:error:|checkpoint (?:creation )?failed\b|checkpoint(?: file)?(?: [\w.-]+)? already exists\b)`)},
	}, nil
}

// RollbackProcedure restores a checkpoint atomically: every difference
// applies or none does.
func (NXOS) RollbackProcedure(name string) (terminal.Procedure, error) {
	if !family.Token(name) {
		return terminal.Procedure{}, driver.ErrUnsupported
	}
	return terminal.Procedure{
		Name:    "rollback",
		Steps:   []terminal.Command{{Text: "rollback running-config checkpoint " + name + " atomic", Timeout: 10 * time.Minute, Allow: terminal.RiskDisruptive}},
		Success: []terminal.Signature{terminal.Sig("rollback_ok", `(?im)^\s*Rollback completed successfully\.?\s*$`)},
		// Line-anchored: NX-OS prints notes such as "Applying config
		// parallelly may fail Rollback verification" on success.
		Failure: []terminal.Signature{terminal.Sig("rollback_failed", `(?im)^\s*(?:ERROR:|Error:|Rollback failed)`)},
	}, nil
}
