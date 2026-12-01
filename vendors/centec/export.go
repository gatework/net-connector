package centec

import (
	"github.com/gatework/net-connector/driver"
	"github.com/gatework/net-connector/terminal"
	"github.com/gatework/net-connector/vendors/internal/family"
)

// ExportInfo declares native text export.
func (CNOS) ExportInfo() driver.ExportInfo {
	return driver.ExportInfo{Protocols: []string{"tftp"}, Extension: ".cfg", Kind: "running", Format: "text"}
}

// ExportProcedure copies the running configuration.
func (CNOS) ExportProcedure(e driver.Export) (terminal.Procedure, error) {
	if e.Protocol != "" && e.Protocol != "tftp" {
		return terminal.Procedure{}, driver.ErrUnsupported
	}
	if err := family.ValidateExport(e.Server, e.File); err != nil {
		return terminal.Procedure{}, err
	}
	cmd := "copy running-config"
	switch e.SourceInterface {
	case "":
	case "management":
		cmd += " mgmt-if"
	case "data":
	default:
		return terminal.Procedure{}, driver.ErrUnsupported
	}
	cmd += " tftp://" + e.Server + "/" + e.File
	return terminal.Procedure{Name: "export", Steps: []terminal.Command{{Text: cmd, Timeout: e.Timeout}}, Success: []terminal.Signature{terminal.Sig("file_sent", `(?im)^\s*Sent (?P<bytes>[1-9][0-9]*) bytes in [0-9.]+ seconds?\.?\s*$`)}, Failure: family.FileFailed()}, nil
}
