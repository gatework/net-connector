package connector_test

import (
	"context"
	"fmt"
	"slices"
	"testing"

	"github.com/gatework/expect/record"
	"github.com/gatework/net-connector/connector"
	"github.com/gatework/net-connector/connectortest"
	"github.com/gatework/net-connector/vendors"
	"github.com/gatework/netops/change"
	"github.com/gatework/netops/credential"
	"github.com/gatework/netops/secret"
)

// BenchmarkPreflight excludes the wire and login. Use the terminal benchmarks
// separately for response matching, settling and rendering.
func BenchmarkPreflight(b *testing.B) {
	for _, size := range []int{1, 100, 1000} {
		for _, enabled := range []bool{false, true} {
			b.Run(fmt.Sprintf("lines=%d/callbacks=%t", size, enabled), func(b *testing.B) {
				steps := append(slices.Clone(h3cLogin), connectortest.Hangup("quit\n"))
				o := connector.Options{Registry: vendors.Builtin(), Transport: connectortest.NewDialer(b, steps), Credentials: credential.Static{Username: "operator", Password: secret.New("fixture")}, Recorder: record.Disabled()}
				if enabled {
					o.Observe = func(context.Context, connector.Event) {}
					o.Policies = []connector.Policy{func(context.Context, connector.Check) error { return nil }}
				}
				d, err := connector.NewDialer(o)
				if err != nil {
					b.Fatal(err)
				}
				s, err := d.Dial(b.Context(), dev("h3c"))
				if err != nil {
					b.Fatal(err)
				}
				defer s.Close()
				lines := make([]change.Command, size)
				for i := range lines {
					lines[i] = change.Command{Text: fmt.Sprintf("description port%d", i), Sensitive: i%10 == 0}
				}
				b.ReportAllocs()
				for b.Loop() {
					if err := s.Preflight(b.Context(), lines, "", false); err != nil {
						b.Fatal(err)
					}
				}
			})
		}
	}
}
