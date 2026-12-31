package paloalto

import "github.com/gatework/net-connector/driver"

// TelemetryCommands returns the established default runtime probes.
func (PANOS) TelemetryCommands() []string {
	const env = "show system environmentals " //nolint:misspell // literal PAN-OS syntax
	return []string{
		"show interface all",
		"show counter interface all",
		"show lacp aggregate-ethernet all",
		"show running resource-monitor second last 5",
		"show system resources",
		env + "thermal",
		"show arp all",
		"show mac all",
		"show transceiver all",
		env + "fans",
		env + "power",
		"show log system severity greater-than-or-equal high receive_time in last-24-hrs",
		"show system info",
		"show clock",
		"show ntp",
	}
}

// RoutingCommands returns the table and neighbor probes.
func (PANOS) RoutingCommands() []driver.RoutingCommand {
	return []driver.RoutingCommand{
		{Text: "show routing fib", Kind: "table"},
		{Text: "show routing protocol ospf neighbor", Kind: "ospf", Family: "ipv4"},
		{Text: "show routing protocol bgp summary", Kind: "bgp"},
		{Text: "show lldp neighbors all", Kind: "lldp"},
	}
}
