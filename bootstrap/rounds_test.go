package bootstrap_test

import (
	"net/netip"
	"testing"

	"github.com/gatework/net-connector/bootstrap"
	"github.com/gatework/netops/v2/admission"
	"github.com/gatework/netops/v2/budget"
)

func TestScheduledRoundBudgets(t *testing.T) {
	t.Parallel()
	// A scheduler owns one connection pool and binds a new request to the
	// original parent for every round. The same job directory is reused.
	var service bootstrap.ServiceLimits
	cfg := admission.Config{Dir: t.TempDir(), Module: "wireless", Publication: "wireless", MaxParallel: 50, ModuleParallel: 10, Parallel: 10}
	host := netip.MustParseAddr("192.0.2.1")
	var previous *budget.Budget
	for round := range 3 {
		ctx, err := service.Local(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		ctx, finish, err := admission.Begin(ctx, cfg)
		if err != nil {
			t.Fatal(err)
		}
		func() {
			defer finish()
			b := budget.FromContext(ctx)
			if b == nil || b == previous || b.Remaining(host) != 128<<20 || b.ResultRemaining() != 32<<20 {
				t.Fatalf("budget carried over into round %d", round+1)
			}
			if err := b.Charge(ctx, host, b.Remaining(host)); err != nil {
				t.Error(err)
			}
			if err := b.ChargeResult(b.ResultRemaining()); err != nil {
				t.Error(err)
			}
			child, err := bootstrap.LocalCollection(ctx, 50)
			if err != nil || budget.FromContext(child) != b || b.Remaining(host) != 0 {
				t.Fatal("nested work reset an outer budget", err)
			}
			previous = b
		}()
	}
}
