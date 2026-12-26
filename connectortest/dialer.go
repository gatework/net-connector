package connectortest

import (
	"context"
	"io"
	"sync"
	"testing"

	"github.com/gatework/net-connector/transport"
)

// Dialer is a transport.Dialer that serves one script per Dial, in order.
type Dialer struct {
	tb      testing.TB
	mu      sync.Mutex
	scripts [][]Step
	// Auth records the credentials of each Dial.
	Auth []transport.Auth
}

var _ transport.Dialer = (*Dialer)(nil)

// NewDialer returns a dialer for scripts.
func NewDialer(tb testing.TB, scripts ...[]Step) *Dialer {
	tb.Helper()
	return &Dialer{tb: tb, scripts: scripts}
}

// Dial starts the next script.
func (d *Dialer) Dial(ctx context.Context, _ transport.Target, a transport.Auth, _ transport.Window) (conn transport.Connection, err error) {
	attempt := transport.StartAttempt(ctx, transport.ProtocolUnset)
	defer func() { attempt.Handoff(ctx, conn.Stream, err) }()
	if err := ctx.Err(); err != nil {
		return transport.Connection{}, transport.Classify("connectortest: dial", err)
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	d.Auth = append(d.Auth, a)
	if len(d.scripts) == 0 {
		d.tb.Error("connectortest: unexpected dial")
		return transport.Connection{}, io.ErrUnexpectedEOF
	}
	s := d.scripts[0]
	d.scripts = d.scripts[1:]
	stream, _ := Start(d.tb, s...)
	return transport.Connection{Stream: stream}, nil
}
