package radware

import (
	"regexp"

	"github.com/gatework/net-connector/driver"
	"github.com/gatework/net-connector/terminal"
	"github.com/gatework/net-connector/vendors/internal/family"
)

// ExportInfo declares native compressed export.
func (Alteon) ExportInfo() driver.ExportInfo {
	return driver.ExportInfo{Protocols: []string{"tftp"}, Extension: ".tgz", Kind: "native_archive", Format: "binary"}
}

// ExportProcedure supplies only the known native export questions.
func (Alteon) ExportProcedure(e driver.Export) (terminal.Procedure, error) {
	if e.Protocol != "" && e.Protocol != "tftp" {
		return terminal.Procedure{}, driver.ErrUnsupported
	}
	if err := family.ValidateExport(e.Server, e.File); err != nil {
		return terminal.Procedure{}, err
	}
	cmd := "/cfg/ptcfg " + e.Server + " -tftp"
	switch e.SourceInterface {
	case "":
	case "management":
		cmd += " -mgmt"
	case "data":
		cmd += " -data"
	default:
		return terminal.Procedure{}, driver.ErrUnsupported
	}
	rules := []terminal.Rule{{Name: "remote_host", Pattern: `(?i)Enter (?:hostname|IP address)[^\r\n]*:`, Reply: terminal.Answer(e.Server)}, {Name: "remote_filename", Pattern: `(?i)Enter name of (?:\.tgz )?file[^\r\n]*:`, Reply: terminal.Answer(e.File)}, {Name: "remote_username", Pattern: `(?i)Enter username[^\r\n]*:`, Reply: terminal.Enter()}, {Name: "exclude_private_keys", Pattern: `(?i)Include private keys\?\s*\[y/n\]:`, Reply: terminal.Answer("n")}, {Name: "native_indices", Pattern: `(?i)Enter "?mansync"?[^\r\n]*:`, Reply: terminal.Answer("mansync")}}
	return terminal.Procedure{Name: "export", Steps: []terminal.Command{{Text: cmd, Rules: rules, Timeout: e.Timeout}}, Success: []terminal.Signature{terminal.Sig("file_sent", `(?im)^\s*Current config successfully transferred to `+regexp.QuoteMeta(e.Server)+`:(?P<file>\S+)\s*$`)}, Failure: family.FileFailed()}, nil
}
