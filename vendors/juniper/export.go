package juniper

import (
	"cmp"
	"regexp"
	"strings"
	"time"

	"github.com/gatework/net-connector/driver"
	"github.com/gatework/net-connector/terminal"
	"github.com/gatework/net-connector/vendors/internal/family"
)

// ExportInfo declares native running-configuration remote exports.
func (Junos) ExportInfo() driver.ExportInfo {
	return driver.ExportInfo{Protocols: []string{"scp", "ftp"}, Extension: ".cfg", Kind: "running", Format: "text"}
}

// ExportProcedure exports the running configuration and requires its exact destination receipt.
func (Junos) ExportProcedure(e driver.Export) (terminal.Procedure, error) {
	if e.Protocol != "scp" && e.Protocol != "ftp" {
		return terminal.Procedure{}, driver.ErrUnsupported
	}
	if err := family.ValidateExport(e, e.Username); err != nil {
		return terminal.Procedure{}, err
	}
	if e.Username == "" || strings.ContainsAny(e.Password.Reveal(), "\r\n\x00") {
		return terminal.Procedure{}, driver.ErrUnsupported
	}
	dest := string(e.Protocol) + "://" + e.Username + "@" + e.Server + "/" + e.File
	command := terminal.Command{Text: "show configuration | save " + dest, Timeout: cmp.Or(e.Timeout, 3*time.Minute)}
	if !e.Password.Empty() {
		command.Rules = []terminal.Rule{{Name: "remote_password", Pattern: `(?i)(?:^|[\r\n])[ \t]*(?:password|password for ` + regexp.QuoteMeta(e.Username+"@"+e.Server) + `):[ \t]*`, Reply: terminal.Reply{Value: e.Password}, Limit: 1}}
	}
	return terminal.Procedure{
		Name:    "export",
		Steps:   []terminal.Command{command},
		Success: []terminal.Signature{family.UploadProof(`(?m)^\s*Wrote (?P<lines>[1-9][0-9]*) lines of output to '` + regexp.QuoteMeta(dest) + `'\s*$`)},
		Failure: family.FileFailed(),
	}, nil
}
