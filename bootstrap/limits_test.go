package bootstrap_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/gatework/net-connector/bootstrap"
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
