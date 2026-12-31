package cisco

import "github.com/gatework/net-connector/driver"

// TelemetryCommands returns the established default runtime probes.
func (NXOS) TelemetryCommands() []string {
	return []string{
		"show interface status",
		"show interface transceiver details",
		"show port-channel summary",
		"show system resources",
		"show environment",
		"show interface counters",
		"show interface counters errors",
		"show interface",
		"show ip arp vrf all",
		"show mac address-table",
		"show ip interface brief vrf all",
		"show interface description",
		"show logging last 100",
		"show interface status err-disabled",
		"show version",
		"show clock",
		"show ntp peer-status",
		"show vrf",
		"show ip route summary vrf all",
		"show ipv6 route summary vrf all",
	}
}

// RoutingCommands returns the table and neighbor probes.
func (NXOS) RoutingCommands() []driver.RoutingCommand {
	return []driver.RoutingCommand{
		{Text: "show ip route vrf all", Kind: "table", Family: "ipv4"},
		{Text: "show ip ospf neighbors vrf all", Kind: "ospf", Family: "ipv4"},
		{Text: "show bgp vrf all all summary", Kind: "bgp"},
		{Text: "show lldp neighbors detail", Kind: "lldp"},
		{Text: "show cdp neighbors detail", Kind: "cdp"},
		{Text: "show ipv6 route vrf all", Kind: "table", Family: "ipv6", Optional: true},
	}
}

// DependentReads returns collection constraints for this platform.
func (NXOS) DependentReads() []driver.DependentRead {
	return []driver.DependentRead{
		{Command: "show ipv6 route vrf all", Feature: "ipv6"},
	}
}

// TelemetryCommands returns the established default runtime probes.
func (IOS) TelemetryCommands() []string {
	return []string{
		"show interfaces status",
		"show interfaces transceiver detail",
		"show etherchannel summary",
		"show processes cpu sorted",
		"show processes memory sorted",
		"show environment all",
		"show interfaces",
		"show ip arp",
		"show mac address-table",
		"show ip interface brief",
		"show interfaces description",
		"show logging | include -[0-3]-",
		"show interfaces status err-disabled",
		"show errdisable recovery",
		"show version",
		"show clock detail",
		"show ntp status",
		"show ntp associations",
		"show vrf",
		"show ip route summary",
		"show ipv6 route summary",
	}
}

// RoutingCommands returns the table and neighbor probes.
func (IOS) RoutingCommands() []driver.RoutingCommand {
	return []driver.RoutingCommand{
		{Text: "show ip route", Kind: "table", Family: "ipv4"},
		{Text: "show ipv6 route", Kind: "table", Family: "ipv6"},
		{Text: "show ip ospf neighbor", Kind: "ospf", Family: "ipv4"},
		{Text: "show ip bgp summary", Kind: "bgp", Family: "ipv4"},
		{Text: "show lldp neighbors detail", Kind: "lldp"},
		{Text: "show cdp neighbors detail", Kind: "cdp"},
		{Text: "show bgp ipv6 unicast summary", Kind: "bgp", Family: "ipv6", Optional: true},
	}
}

// DependentReads returns collection constraints for this platform.
func (IOS) DependentReads() []driver.DependentRead {
	return []driver.DependentRead{
		{Command: "show ip route vrf {vrf}", Feature: "vrf"},
		{Command: "show ipv6 route vrf {vrf}", Feature: "ipv6"},
		{Command: "show bgp ipv6 unicast summary", Feature: "bgp_ipv6"},
	}
}
