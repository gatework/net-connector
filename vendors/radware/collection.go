package radware

import "github.com/gatework/net-connector/driver"

// TelemetryCommands returns the established default runtime probes.
func (Alteon) TelemetryCommands() []string {
	return []string{
		"/info/sys/general",
		"/info/link",
		"/info/port",
		"/info/transceiver",
		"/info/l2/trunk",
		"/info/l3/ip",
		"/stats/mp/cpu",
		"/stats/sp/allcpu",
		"/stats/sp/allmem",
		"/info/sys/temp",
		"/info/sys/fan",
		"/info/sys/ps",
		"/info/l3/arp/dump",
		"/info/l2/fdb/dump",
		"/info/l3/ha",
		"/info/sys/log",
		"/info/sys/time",
		"/stats/sys/ntp",
	}
}

// RoutingCommands returns the table and neighbor probes.
func (Alteon) RoutingCommands() []driver.RoutingCommand {
	return []driver.RoutingCommand{
		{Text: "/info/l3/route/dump", Kind: "table", Family: "ipv4"},
		{Text: "/info/l3/bgp/summary", Kind: "bgp"},
		{Text: "/info/l3/ospf/nbr", Kind: "ospf", Family: "ipv4"},
	}
}

// DependentReads returns collection constraints for this platform.
func (Alteon) DependentReads() []driver.DependentRead {
	return []driver.DependentRead{
		{Command: "/info/l3/ip", AfterRuntime: true},
	}
}
