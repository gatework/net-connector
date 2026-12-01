package hillstone

import (
	"github.com/gatework/net-connector/driver"
	"github.com/gatework/net-connector/terminal"
	"github.com/gatework/net-connector/vendors/internal/family"
)

// ExportInfo declares native startup configuration export.
func (StoneOS) ExportInfo() driver.ExportInfo {
	return driver.ExportInfo{Protocols: []string{"tftp"}, Extension: ".dat", Kind: "startup", Format: "binary"}
}

// ExportProcedure requires the server-selected filename in the receipt.
func (StoneOS) ExportProcedure(e driver.Export) (terminal.Procedure, error) {
	if e.Protocol != "" && e.Protocol != "tftp" {
		return terminal.Procedure{}, driver.ErrUnsupported
	}
	vrf := e.VRF
	if vrf == "" {
		vrf = "mgt-vr"
	}
	if err := family.ValidateExport(e.Server, e.File, vrf); err != nil {
		return terminal.Procedure{}, err
	}
	return terminal.Procedure{Name: "export", Steps: []terminal.Command{{Text: "export configuration startup to tftp server " + e.Server + " vrouter " + vrf + " " + e.File, Timeout: e.Timeout}}, Success: []terminal.Signature{terminal.Sig("file_sent", `(?im)^\s*Export ok\s*,\s*target file name (?P<file>\S+)\s*$`)}, Failure: family.FileFailed()}, nil
}
