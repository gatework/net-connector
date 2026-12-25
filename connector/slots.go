package connector

import (
	"context"
	"net/netip"
	"sync"

	"github.com/gatework/net-connector/transport"
	"github.com/gatework/netops/failure"
)

// slots shares one semaphore between all dials and probes for an address.
type slots struct {
	limit int
	mu    sync.Mutex
	held  map[netip.Addr]*deviceSlots
}

type deviceSlots struct {
	inUse chan struct{}
	refs  int // holders and waiters, protected by slots.mu
}

func newSlots(limit int) *slots {
	return &slots{limit: limit, held: make(map[netip.Addr]*deviceSlots)}
}

// acquire returns a release function owned by the dial or its session.
func (s *slots) acquire(ctx context.Context, addr netip.Addr) (func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, transport.Classify("connector: device sessions", err)
	}
	if s.limit == 0 {
		return func() {}, nil
	}
	key := addr.Unmap()
	s.mu.Lock()
	d := s.held[key]
	if d == nil {
		d = &deviceSlots{inUse: make(chan struct{}, s.limit)}
		s.held[key] = d
	}
	d.refs++
	s.mu.Unlock()

	select {
	case d.inUse <- struct{}{}:
		if ctx.Err() == nil {
			return func() {
				<-d.inUse
				s.drop(key, d)
			}, nil
		}
		<-d.inUse // cancellation raced with admission
	case <-ctx.Done():
	}
	s.drop(key, d)
	return nil, failure.Wrap(failure.CodeBusy, "connector: device sessions", ctx.Err()).Because("per_device_limit")
}

// An empty channel can still have waiters about to acquire it. Forget the
// address only when nobody can use its semaphore again.
func (s *slots) drop(key netip.Addr, d *deviceSlots) {
	s.mu.Lock()
	defer s.mu.Unlock()
	d.refs--
	if d.refs == 0 {
		delete(s.held, key)
	}
}
