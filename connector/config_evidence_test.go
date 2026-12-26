package connector_test

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/gatework/net-connector/connector"
	"github.com/gatework/net-connector/connectortest"
	"github.com/gatework/net-connector/driver"
	"github.com/gatework/net-connector/vendors"
	"github.com/gatework/netops/capture"
	"github.com/gatework/netops/failure"
	"github.com/gatework/netops/ops"
)

// A telemetry inventory may use an alias. Its archived body and online
// observation must pass the same grammar, including a misleading trailer.
func TestAliasConfigurationEvidence(t *testing.T) {
	t.Parallel()
	const alias = "inventory-comware"
	reg, err := vendors.Builtin().WithAliases(map[string]string{alias: "h3c"})
	if err != nil {
		t.Fatal(err)
	}
	drv, err := reg.Lookup(alias)
	if err != nil {
		t.Fatal(err)
	}
	plan, err := driver.ReadConfigPlan(drv)
	if err != nil {
		t.Fatal(err)
	}
	const command = "display current-configuration"
	if !slices.Equal(plan.Commands(), []string{command}) {
		t.Fatalf("config plan %v", plan.Commands())
	}
	for _, tc := range []struct {
		name string
		body []string
		code failure.Code
	}{
		{"complete", []string{"sysname core-1", "return"}, failure.CodeUnset},
		{"truncated", []string{"sysname core-1"}, failure.CodeIncomplete},
		{"rejected", []string{"% Unrecognized command found at '^' position.", "return"}, failure.CodeRejected},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			script := append(slices.Clone(h3cLogin),
				reply(command+"\n", command+"\r\n"+strings.Join(tc.body, "\r\n")+"\r\n<core-1>"),
				connectortest.Hangup("quit\n"))
			o := options(t, connectortest.NewDialer(t, script))
			o.Registry = reg
			o.Identity = connector.IdentityEnforce
			d, err := connector.NewDialer(o)
			if err != nil {
				t.Fatal(err)
			}
			target := dev(alias)
			target.Name = "core-1"
			op, closeErr := d.Port().Open(t.Context(), target, func(ctx context.Context, s ops.Session) error {
				text, raw, liveErr := ops.CaptureConfig(ctx, s)
				replayed, replayErr := plan.VerifyOutput(ctx, capture.Output{
					Command: command, Prompt: "<core-1>",
					Raw: command + "\r\n" + strings.Join(tc.body, "\r\n") + "\r\n<core-1>",
				})
				if failure.Primary(liveErr) != tc.code || failure.Primary(replayErr) != tc.code ||
					text != replayed || (text == "") != (tc.code != failure.CodeUnset) ||
					len(raw.Outputs) != 1 || raw.Outputs[0].Command != command || raw.Outputs[0].RecordedAt.IsZero() ||
					raw.Outputs[0].OK() != (tc.code == failure.CodeUnset) {
					t.Errorf("configuration evidence mismatch: online=%v replay=%v outputs=%d", liveErr, replayErr, len(raw.Outputs))
				}
				return nil
			})
			if op != nil || closeErr != nil {
				t.Fatal(op, closeErr)
			}
		})
	}
}
