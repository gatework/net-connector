package vendors_test

import (
	"strings"
	"testing"

	"github.com/gatework/net-connector/driver"
	"github.com/gatework/net-connector/vendors"
)

func TestCollectionDeclarations(t *testing.T) {
	t.Parallel()
	registry := vendors.Builtin()
	for _, key := range []string{"h3c", "h3c_wireless", "cisco_ios", "cisco_nxos", "radware", "palo_alto", "hillstone"} {
		t.Run(key, func(t *testing.T) {
			t.Parallel()
			d, _ := registry.Lookup(key)
			telemetry, ok := driver.As[driver.TelemetryReader](d)
			if !ok || len(telemetry.TelemetryCommands()) == 0 {
				t.Fatal("missing telemetry catalog")
			}
			routing, ok := driver.As[driver.RoutingReader](d)
			if !ok || len(routing.RoutingCommands()) == 0 {
				t.Fatal("missing routing catalog")
			}
			commands := telemetry.TelemetryCommands()
			for _, cmd := range routing.RoutingCommands() {
				if cmd.Kind == "" {
					t.Errorf("missing probe type for %q", cmd.Text)
				}
				commands = append(commands, cmd.Text)
			}
			policy := readPolicy(t, key)
			seen := map[string]bool{}
			for _, command := range commands {
				if seen[command] || !policy.ReadOnly(command) {
					t.Errorf("duplicate or rejected probe %q", command)
				}
				seen[command] = true
			}
			testGuards(t, d, policy)
		})
	}
}

func testGuards(t *testing.T, d driver.Driver, policy driver.ReadOnly) {
	t.Helper()
	guards, ok := driver.As[driver.DependentReader](d)
	if !ok {
		if d.Platform() != "palo_alto" {
			t.Error("missing conditional probes")
		}
		return
	}
	for index, probe := range guards.DependentReads() {
		if !policy.ReadOnly(strings.ReplaceAll(probe.Command, "{vrf}", "staff")) {
			t.Errorf("rejected conditional probe %q", probe.Command)
		}
		if len(probe.ExceptModels) > 0 {
			probe.ExceptModels[0] = ""
			if guards.DependentReads()[index].ExceptModels[0] == "" {
				t.Error("shared mutable model guard")
			}
		}
	}
}
