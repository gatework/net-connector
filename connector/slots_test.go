package connector

import (
	"context"
	"errors"
	"net/netip"
	"testing"
	"testing/synctest"

	"github.com/gatework/netops/v2/failure"
)

func TestSlotsReleaseIdleAddresses(t *testing.T) {
	t.Parallel()
	s := &Limiter{perDevice: 1}
	limits := connectionLimits{shared: s}
	addr := netip.MustParseAddr("192.0.2.1")
	for range 512 {
		release, err := limits.reserve(t.Context(), addr, true)
		if err != nil {
			t.Fatal(err)
		}
		release()
		addr = addr.Next()
	}
	if n := len(s.held); n != 0 {
		t.Fatalf("retained %d idle device limits", n)
	}
}

func TestSlotsWaitersShareOneLimit(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		s := &Limiter{perDevice: 1}
		limits := connectionLimits{shared: s}
		addr := netip.MustParseAddr("192.0.2.1")
		release, err := limits.reserve(t.Context(), addr, true)
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		cancelled := make(chan error, 1)
		go func() {
			_, err := limits.reserve(ctx, addr, true)
			cancelled <- err
		}()
		next := make(chan func(), 1)
		go func() {
			free, err := limits.reserve(t.Context(), netip.AddrFrom16(addr.As16()), true)
			if err != nil {
				t.Errorf("acquire: %v", err)
			}
			next <- free
		}()
		synctest.Wait()
		cancel()
		if err := <-cancelled; !errors.Is(err, context.Canceled) || failure.Primary(err) != failure.CodeBusy {
			t.Fatalf("cancelled waiter: %v", err)
		}
		if len(s.held) != 1 || len(next) != 0 {
			t.Fatal("cancelling a waiter released the occupied slot")
		}
		release()
		free := <-next
		if free == nil || len(s.held) != 1 {
			t.Fatal("lost device limit during handoff")
		}
		free()
		if len(s.held) != 0 {
			t.Fatal("last release did not remove the device limit")
		}
	})
}

func TestLimiterWaiterHoldsNeitherPool(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		shared, err := NewLimiter(2, 1)
		if err != nil {
			t.Fatal(err)
		}
		local, err := NewLimiter(0, 1)
		if err != nil {
			t.Fatal(err)
		}
		hot := netip.MustParseAddr("192.0.2.1")
		first, err := (connectionLimits{shared: shared}).reserve(t.Context(), hot, true)
		if err != nil {
			t.Fatal(err)
		}
		defer first()
		limits := connectionLimits{local: local, shared: shared}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		done := make(chan error, 1)
		go func() {
			_, err := limits.reserve(ctx, hot, true)
			done <- err
		}()
		synctest.Wait()
		if local.active != 0 || shared.active != 1 {
			t.Fatal("waiter retained capacity")
		}
		free, err := limits.reserve(t.Context(), hot.Next(), false)
		if err != nil {
			t.Fatal(err)
		}
		free()
		cancel()
		if err := <-done; !errors.Is(err, context.Canceled) || failure.Reason(err) != "per_device_limit" {
			t.Fatalf("cancelled waiter = %v", err)
		}
		if local.active != 0 || shared.active != 1 {
			t.Fatal("cancellation changed a live reservation")
		}
	})
}
