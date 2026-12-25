package connector

import (
	"context"
	"errors"
	"net/netip"
	"testing"
	"testing/synctest"

	"github.com/gatework/netops/failure"
)

func TestSlotsReleaseIdleAddresses(t *testing.T) {
	t.Parallel()
	s := newSlots(1)
	addr := netip.MustParseAddr("192.0.2.1")
	for range 512 {
		release, err := s.acquire(t.Context(), addr)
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
		s := newSlots(1)
		addr := netip.MustParseAddr("192.0.2.1")
		release, err := s.acquire(t.Context(), addr)
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		cancelled := make(chan error, 1)
		go func() {
			_, err := s.acquire(ctx, addr)
			cancelled <- err
		}()
		next := make(chan func(), 1)
		go func() {
			free, err := s.acquire(t.Context(), netip.AddrFrom16(addr.As16()))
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
