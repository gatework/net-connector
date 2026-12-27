package connector

import (
	"context"
	"net/netip"
	"sync"

	"github.com/gatework/net-connector/transport"
	"github.com/gatework/netops/v2/failure"
)

// Limiter bounds connections across dialers sharing a service. Its zero value
// is unlimited. A Limiter must not be copied after first use.
type Limiter struct {
	mu               sync.Mutex
	total, perDevice int
	active           int
	held             map[netip.Addr]int
	changed          chan struct{}
}

// NewLimiter sets a total limit and one limit per management address. A zero
// disables that dimension. Negative limits are invalid.
func NewLimiter(total, perDevice int) (*Limiter, error) {
	if total < 0 || perDevice < 0 {
		return nil, failure.New(failure.CodeInvalid, "connector: negative session limit")
	}
	return &Limiter{total: total, perDevice: perDevice}, nil
}

type limiterKey struct{}

// WithLimiter supplies the same service-wide limits to Dial, Open and Detect.
// A session keeps these limits for independent file connections even if the
// caller uses a different context for Backup. An outer limiter takes precedence.
func WithLimiter(ctx context.Context, l *Limiter) context.Context {
	if l == nil || ctx.Value(limiterKey{}) != nil {
		return ctx
	}
	return context.WithValue(ctx, limiterKey{}, l)
}

// The local dialer limit and service limit both apply. Only the former
// belongs to a single dialer. No process-global mutable state is needed.
type connectionLimits struct{ local, shared *Limiter }

func (limits connectionLimits) reserve(ctx context.Context, addr netip.Addr, wait bool) (func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, transport.Classify("connector: device sessions", err)
	}
	addr = addr.Unmap()
	for {
		ch, reason := limits.local.take(addr, wait)
		if reason == "" {
			ch, reason = limits.shared.take(addr, wait)
			if reason == "" {
				release := func() { limits.shared.drop(addr); limits.local.drop(addr) }
				if err := ctx.Err(); err != nil {
					release()
					return nil, transport.Classify("connector: device sessions", err)
				}
				return release, nil
			}
			// A waiter never holds capacity in either pool.
			limits.local.drop(addr)
		}
		if !wait {
			return nil, failure.New(failure.CodeBusy, "connector: device sessions").Because(reason)
		}
		select {
		case <-ch:
		case <-ctx.Done():
		}
		// A release (possibly for another device) can race cancellation.
		// Preserve the binding limit once we have actually waited.
		if err := ctx.Err(); err != nil {
			return nil, failure.Wrap(failure.CodeBusy, "connector: device sessions", err).Because(reason)
		}
	}
}

// Check both dimensions under one lock. A hot address must not occupy a
// global connection while it is waiting for a device slot.
func (l *Limiter) take(addr netip.Addr, wait bool) (<-chan struct{}, string) {
	if l == nil || l.total == 0 && l.perDevice == 0 {
		return nil, ""
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	var reason string
	switch {
	case l.perDevice > 0 && l.held[addr] >= l.perDevice:
		reason = "per_device_limit"
	case l.total > 0 && l.active >= l.total:
		reason = "connection_limit"
	default:
		l.active++
		if l.perDevice > 0 {
			if l.held == nil {
				l.held = make(map[netip.Addr]int)
			}
			l.held[addr]++
		}
		return nil, ""
	}
	if wait && l.changed == nil {
		l.changed = make(chan struct{})
	}
	return l.changed, reason
}

func (l *Limiter) drop(addr netip.Addr) {
	if l == nil || l.total == 0 && l.perDevice == 0 {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.active--
	if l.perDevice > 0 {
		l.held[addr]--
		if l.held[addr] == 0 {
			delete(l.held, addr)
		}
	}
	if l.changed != nil {
		close(l.changed)
		l.changed = nil
	}
}
