package paloalto

import (
	"github.com/gatework/net-connector/driver"
	"github.com/gatework/net-connector/terminal"
	"github.com/gatework/net-connector/vendors/internal/family"
)

// ExportInfo declares the fixed-name native XML export.
func (PANOS) ExportInfo() driver.ExportInfo {
	return driver.ExportInfo{Protocols: []string{"tftp"}, Extension: ".xml", Kind: "running", Format: "xml", FixedFile: "running-config.xml"}
}

// ExportProcedure requires a positive sent-bytes signature.
func (PANOS) ExportProcedure(e driver.Export) (terminal.Procedure, error) {
	if e.Protocol != "" && e.Protocol != "tftp" {
		return terminal.Procedure{}, driver.ErrUnsupported
	}
	if err := family.ValidateExport(e.Server, "running-config.xml"); err != nil {
		return terminal.Procedure{}, err
	}
	return terminal.Procedure{Name: "export", Steps: []terminal.Command{{Text: "tftp export configuration to " + e.Server + " from running-config.xml", Timeout: e.Timeout}}, Success: []terminal.Signature{terminal.Sig("file_sent", `(?im)^\s*Sent (?P<bytes>[1-9][0-9]*) bytes(?:[^\r\n]*)$`)}, Failure: family.FileFailed()}, nil
}
