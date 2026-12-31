package driver

// TelemetryReader describes a platform's established read-only runtime probes.
// These declarations neither schedule commands nor grant permission to run them.
//
//nolint:iface // optional catalog contract between vendor drivers and downstream generators
type TelemetryReader interface {
	TelemetryCommands() []string
}

// RoutingCommand is a complete read of a routing table or a neighbor protocol.
// An empty family is independent of the requested address family.
type RoutingCommand struct {
	Text     string
	Kind     string
	Family   string
	Optional bool
}

// RoutingReader lists platform-specific table and neighbor probes.
//
//nolint:iface // optional catalog contract between vendor drivers and downstream generators
type RoutingReader interface {
	RoutingCommands() []RoutingCommand
}

// DependentRead describes a read guarded by observed features, model or
// runtime discovery. A {vrf} template is not an executable command.
type DependentRead struct {
	ExceptModels []string
	AfterRuntime bool
	Command      string
	Feature      string
}

// DependentReader lists guards and templates used by collection planners.
//
//nolint:iface // optional catalog contract between vendor drivers and downstream generators
type DependentReader interface {
	DependentReads() []DependentRead
}
