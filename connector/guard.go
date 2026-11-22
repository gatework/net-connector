package connector

import (
	"context"
	"io"
	"strings"
	"sync"

	"github.com/gatework/net-connector/terminal"
	"github.com/gatework/net-connector/transport"
	"github.com/gatework/netops/device"
	"github.com/gatework/netops/failure"
)

// observe adapts the Observer to the terminal hook of one device.
func (d *Dialer) observe(dev device.Device) func(terminal.Event) {
	if d.o.Observer == nil {
		return nil
	}
	o, dev := d.o.Observer, dev.Clone()
	return func(ev terminal.Event) { o.Observe(dev, ev) }
}

// fetcher binds the device's transport, when it can pull files, to dev
// and its credentials.
func (d *Dialer) fetcher(dev device.Device) func(context.Context, string, io.Writer) (int64, error) {
	tr, port := d.transport(dev)
	f, ok := transport.FetcherOf(tr)
	if !ok {
		return nil
	}
	limit := int64(d.o.MaxOutput)
	if limit <= 0 {
		limit = 64 << 20
	}
	dev = dev.Clone()
	return func(ctx context.Context, path string, w io.Writer) (int64, error) {
		cr, err := d.o.Credentials.Lookup(ctx, dev)
		if err != nil {
			return 0, failure.Wrap(failure.CodeNoCreds, "connector: credentials", err)
		}
		return f.Fetch(ctx, transport.Target{Host: dev.Mgmt.String(), Port: port},
			transport.Auth{Username: cr.Username, Password: cr.Password, IdentityFile: cr.IdentityFile, Passphrase: cr.KeyPassphrase}, path, w, limit)
	}
}

// checkIdentity compares the prompt's hostname with the inventory name.
// Prompts may truncate long hostnames, so a prompt host that is a prefix
// of the name matches.
func (s *Session) checkIdentity(ctx context.Context, p IdentityPolicy) {
	host, name := strings.ToLower(s.t.Host()), strings.ToLower(s.dev.Name)
	if p == IdentityOff || host == "" || name == "" || strings.HasPrefix(name, host) {
		return
	}
	s.log.WarnContext(ctx, "connector: device hostname differs from inventory", "device", s.dev.Label(), "host", s.t.Host())
	if p == IdentityEnforce {
		s.identity = failure.New(failure.CodeDrifted, "connector: identity").Because("identity_mismatch")
	}
}

// slots bounds concurrent sessions per key.
type slots struct {
	limit int
	mu    sync.Mutex
	held  map[string]chan struct{} // one semaphore per key, kept for reuse
}

func newSlots(limit int) *slots {
	return &slots{limit: limit, held: map[string]chan struct{}{}}
}

// acquire takes a slot for key, waiting until ctx ends.
func (s *slots) acquire(ctx context.Context, key string) (func(), error) {
	if s.limit == 0 {
		return func() {}, nil
	}
	s.mu.Lock()
	ch, ok := s.held[key]
	if !ok {
		ch = make(chan struct{}, s.limit)
		s.held[key] = ch
	}
	s.mu.Unlock()
	select {
	case ch <- struct{}{}:
	case <-ctx.Done():
		return nil, failure.Wrap(failure.CodeBusy, "connector: device sessions", ctx.Err()).Because("per_device_limit")
	}
	return func() { <-ch }, nil
}
