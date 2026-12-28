package bootstrap_test

import (
	"context"
	"errors"
	"net/netip"
	"testing"
	"time"

	"github.com/gatework/net-connector/bootstrap"
	"github.com/gatework/netops/v2/batch"
	"github.com/gatework/netops/v2/budget"
)

func TestServiceLimitsRequestLifetime(t *testing.T) {
	t.Parallel()
	var limits bootstrap.ServiceLimits
	caller, finish := context.WithTimeout(t.Context(), time.Minute)
	defer finish()
	local, err := limits.Local(caller)
	if err != nil {
		t.Fatal(err)
	}
	outer := budget.FromContext(local)
	if outer == nil {
		t.Fatal("missing foreground budget")
	}
	request, cancel, err := limits.Request(local)
	if err != nil {
		t.Fatal(err)
	}
	defer cancel()
	deadline, ok := request.Deadline()
	want, _ := caller.Deadline()
	if !ok || !deadline.Equal(want) || budget.FromContext(request) != outer {
		t.Fatal("request must preserve the caller's shorter deadline and budget")
	}
	cancel()
	if !errors.Is(request.Err(), context.Canceled) || local.Err() != nil {
		t.Fatal("request cancellation must stay local to the request")
	}
	other, stop, err := limits.Request(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	if b := budget.FromContext(other); b == nil || b == outer || other.Err() != nil {
		t.Fatal("independent requests must have distinct budgets and cancellation")
	}
}

func TestLocalCollectionBounds(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		workers int
		valid   bool
	}{
		{"negative", -1, false},
		{"default", 0, true},
		{"one", 1, true},
		{"fifty", 50, true},
		{"maximum", batch.MaxWorkers, true},
		{"exceeds maximum", batch.MaxWorkers + 1, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx, err := bootstrap.LocalCollection(t.Context(), tc.workers)
			if (err == nil) != tc.valid {
				t.Fatalf("workers=%d, error %v", tc.workers, err)
			}
			if !tc.valid {
				return
			}
			b := budget.FromContext(ctx)
			if b == nil || b.ResultRemaining() != 32<<20 {
				t.Fatal("result limit changed")
			}
			host := netip.MustParseAddr("192.0.2.1")
			if b.Remaining(host) != 128<<20 {
				t.Fatal("device limit changed")
			}
			if err := b.Charge(ctx, host, (128<<20)+1); err == nil {
				t.Fatal("device limit not enforced")
			}
			if _, ok := ctx.Deadline(); ok {
				t.Fatal("foreground deadline changed")
			}
		})
	}
}

func TestLocalCollectionPreservesOuterBudget(t *testing.T) {
	t.Parallel()
	outer, err := budget.New(budget.Limits{Request: 4096, Result: 128})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(budget.WithContext(t.Context(), outer), time.Minute)
	defer cancel()
	child, err := bootstrap.LocalCollection(ctx, 50)
	if err != nil {
		t.Fatal(err)
	}
	if budget.FromContext(child) != outer {
		t.Fatal("outer budget replaced")
	}
	cancel()
	if !errors.Is(child.Err(), context.Canceled) {
		t.Fatal("caller cancellation was lost")
	}
}
