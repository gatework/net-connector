package h3c

import "github.com/gatework/net-connector/driver"

func comwareCommands() []string {
	return []string{
		"display interface brief",
		"display transceiver diagnosis interface",
		"display link-aggregation verbose",
		"display cpu-usage",
		"display memory",
		"display environment",
		"display counters rate inbound interface",
		"display counters rate outbound interface",
		"display counters inbound interface",
		"display counters outbound interface",
		"display arp all",
		"display mac-address",
		"display ip interface brief",
		"display interface",
		"display logbuffer reverse size 50",
		"display interface brief down",
		"display stp down-port",
		"display irf",
		"display transceiver manuinfo interface",
		"display irf link",
		"display mad verbose",
		"display version",
		"display clock",
		"display ntp-service sessions",
		"display ip routing-table statistics",
		"display ipv6 routing-table statistics",
	}
}

// TelemetryCommands returns the established default runtime probes.
func (Switch) TelemetryCommands() []string {
	return append(comwareCommands(),
		"display link-flap protection",
		"display irf topology",
		"display ntp status",
		"display ip vpn-instance",
	)
}

// RoutingCommands returns the table and neighbor probes.
func (Switch) RoutingCommands() []driver.RoutingCommand {
	return []driver.RoutingCommand{
		{Text: "display ip routing-table", Kind: "table", Family: "ipv4"},
		{Text: "display ospf peer", Kind: "ospf", Family: "ipv4"},
		{Text: "display lldp neighbor-information list", Kind: "lldp"},
		{Text: "display lldp neighbor-information verbose", Kind: "lldp"},
		{Text: "display bgp peer ipv4 unicast", Kind: "bgp", Family: "ipv4", Optional: true},
		{Text: "display ip routing-table all-routes", Kind: "table", Family: "ipv4", Optional: true},
		{Text: "display ipv6 routing-table", Kind: "table", Family: "ipv6", Optional: true},
	}
}

// DependentReads returns collection constraints for this platform.
func (Switch) DependentReads() []driver.DependentRead {
	return []driver.DependentRead{
		{Command: "display bgp peer ipv4 unicast", Feature: "bgp"},
		{Command: "display ip routing-table all-routes", Feature: "vrf"},
		{Command: "display ipv6 routing-table", Feature: "ipv6"},
	}
}

// TelemetryCommands returns the established default runtime probes.
func (Wireless) TelemetryCommands() []string {
	return append(comwareCommands(), "display ntp-service status")
}

// DependentReads returns collection constraints for this platform.
func (w Wireless) DependentReads() []driver.DependentRead {
	return append(w.comwareSwitch.DependentReads(),
		driver.DependentRead{Command: "display irf", ExceptModels: []string{"WX2580X"}},
		driver.DependentRead{Command: "display irf link", ExceptModels: []string{"WX2580X"}},
		driver.DependentRead{Command: "display ospf peer", ExceptModels: []string{"WX5540H", "WX5540X"}},
	)
}
