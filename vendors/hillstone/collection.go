package hillstone

import "github.com/gatework/net-connector/driver"

// TelemetryCommands returns the established default runtime probes.
func (StoneOS) TelemetryCommands() []string {
	return []string{
		"show interface",
		"show transceiver",
		"show cpu",
		"show memory",
		"show statistics-set predef_if_bw current",
		"show arp",
		"show mac",
		"show ip vrouter",
		"show environment",
		"show logging event severity err",
		"show version",
		"show clock",
		"show ntp status",
	}
}

// RoutingCommands returns the table and neighbor probes.
func (StoneOS) RoutingCommands() []driver.RoutingCommand {
	return []driver.RoutingCommand{
		{Text: "show ip route", Kind: "table", Family: "ipv4"},
		{Text: "show ip ospf neighbor", Kind: "ospf", Family: "ipv4"},
		{Text: "show ip bgp summary", Kind: "bgp", Family: "ipv4"},
		{Text: "show lldp neighbor-information", Kind: "lldp"},
		{Text: "show ipv6 route", Kind: "table", Family: "ipv6", Optional: true},
	}
}

// DependentReads returns collection constraints for this platform.
func (StoneOS) DependentReads() []driver.DependentRead {
	return []driver.DependentRead{
		{Command: "show ip route vrouter {vrf}", Feature: "vrf"},
		{Command: "show ipv6 route", Feature: "ipv6"},
	}
}
