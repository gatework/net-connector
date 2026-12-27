package profiles

import (
	"embed"
	"errors"
	"maps"
	"slices"
	"strings"

	"github.com/sirikothe/gotextfsm"

	"github.com/gatework/netops/v2/facts"
	"github.com/gatework/netops/v2/neighbor"
)

//go:embed facts/*.textfsm neighbor/*.textfsm
var templates embed.FS

type factSpec struct {
	template string
	commands []string
}

func factSpecs() map[string]factSpec {
	comware := factSpec{"comware_display_version", []string{"display version", "display device manuinfo"}}
	return map[string]factSpec{
		"h3c":          comware,
		"h3c_wireless": comware,
		"cisco_ios":    {"ios_show_version", []string{"show version"}},
		"cisco_nxos":   {"nxos_show_version", []string{"show version"}},
		"huawei":       {"vrp_display_version", []string{"display version", "display esn"}},
		"juniper":      {"junos_show_version", []string{"show version | no-more", "show chassis hardware | no-more"}},
		"fortinet":     {"fortios_get_system_status", []string{"get system status"}},
	}
}

// FactsPlatforms lists the platforms with a facts decoder.
func FactsPlatforms() []string { return slices.Sorted(maps.Keys(factSpecs())) }

// Facts returns the probes used to identify a device.
func Facts(platform string) (facts.Probe, bool) {
	spec, ok := factSpecs()[platform]
	if !ok {
		return facts.Probe{}, false
	}
	return facts.Probe{Commands: spec.commands, Decode: func(outputs []string) (facts.Facts, error) {
		text := strings.ReplaceAll(strings.Join(outputs, "\n"), "\r", "")
		rows, err := decode("facts/"+spec.template, text)
		if err != nil || len(rows) != 1 {
			return facts.Facts{}, facts.ErrUnrecognized
		}
		row := rows[0]
		return facts.Facts{Hostname: field(row, "HOSTNAME"), Model: field(row, "MODEL"), Serial: field(row, "SERIAL"), Version: field(row, "VERSION"), Uptime: field(row, "UPTIME")}, nil
	}}, true
}

type neighborSpec struct {
	command  string
	protocol neighbor.Protocol
	template string
	count    func(text string) (int, bool)
}

func neighborSpecs() map[string]neighborSpec {
	comware := neighborSpec{"display lldp neighbor-information list", neighbor.LLDP, "comware_lldp_list", comwareCount}
	return map[string]neighborSpec{
		"h3c":          comware,
		"h3c_wireless": comware,
		"cisco_ios":    {"show cdp neighbors detail", neighbor.CDP, "ios_cdp_detail", iosCount},
		"cisco_nxos":   {"show cdp neighbors detail", neighbor.CDP, "nxos_cdp_detail", nxosCount},
		"huawei":       {"display lldp neighbor brief", neighbor.LLDP, "vrp_lldp_brief", vrpCount},
		"juniper":      {"show lldp neighbors detail | no-more", neighbor.LLDP, "junos_lldp_detail", junosCount},
		"hillstone":    {"show lldp neighbor-information", neighbor.LLDP, "hillstone_lldp", hillstoneCount},
		"palo_alto":    {"show lldp neighbors all", neighbor.LLDP, "panos_lldp_all", panosCount},
	}
}

// NeighborPlatforms lists the platforms with a discovery decoder.
func NeighborPlatforms() []string { return slices.Sorted(maps.Keys(neighborSpecs())) }

// Neighbor returns the platform discovery command and decoder.
func Neighbor(platform string) (neighbor.Probe, bool) {
	spec, ok := neighborSpecs()[platform]
	if !ok {
		return neighbor.Probe{}, false
	}
	return neighbor.Probe{Command: spec.command, Protocol: spec.protocol, Count: spec.count, Decode: func(text string) ([]neighbor.Neighbor, error) {
		rows, err := decode("neighbor/"+spec.template, text)
		if err != nil {
			return nil, neighbor.ErrParse
		}
		result := make([]neighbor.Neighbor, len(rows))
		for i, row := range rows {
			result[i] = neighbor.Neighbor{LocalPort: field(row, "LOCAL_PORT"), System: field(row, "SYSTEM"), Port: field(row, "PORT"), ChassisID: field(row, "CHASSIS_ID")}
		}
		return result, nil
	}}, true
}

// Each decode owns the mutable TextFSM state. Parser errors may contain
// device output, so the public errors identify only the failed probe.
func decode(name, text string) ([]map[string]any, error) {
	body, err := templates.ReadFile(name + ".textfsm")
	if err != nil {
		return nil, errors.New("profiles: missing template")
	}
	var fsm gotextfsm.TextFSM
	if err := fsm.ParseString(string(body)); err != nil {
		return nil, errors.New("profiles: invalid template")
	}
	var out gotextfsm.ParserOutput
	if err := out.ParseTextString(text, fsm, true); err != nil {
		return nil, errors.New("profiles: invalid response")
	}
	return out.Dict, nil
}

func field(row map[string]any, name string) string {
	s, _ := row[name].(string)
	return strings.TrimSpace(s)
}
