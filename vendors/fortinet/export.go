package fortinet

import (
	"github.com/gatework/net-connector/driver"
	"github.com/gatework/net-connector/terminal"
	"github.com/gatework/net-connector/vendors/internal/family"
)

// ExportInfo declares native text configuration export.
func (FortiOS) ExportInfo() driver.ExportInfo {
	return driver.ExportInfo{Protocols: []string{"tftp"}, Extension: ".cfg", Kind: "running", Format: "text"}
}

// ExportProcedure requires the platform's positive upload signature.
func (FortiOS) ExportProcedure(e driver.Export) (terminal.Procedure, error) {
	if e.Protocol != "" && e.Protocol != "tftp" {
		return terminal.Procedure{}, driver.ErrUnsupported
	}
	if err := family.ValidateExport(e.Server, e.File); err != nil {
		return terminal.Procedure{}, err
	}
	return terminal.Procedure{Name: "export", Steps: []terminal.Command{{Text: "execute backup full-config tftp " + e.File + " " + e.Server, Timeout: e.Timeout}}, Success: []terminal.Signature{terminal.Sig("file_sent", `(?im)^\s*Send config file to tftp server OK\.?\s*$`)}, Failure: family.FileFailed()}, nil
}
