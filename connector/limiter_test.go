package connector_test

import (
	"context"
	"errors"
	"net/netip"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gatework/net-connector/connector"
	"github.com/gatework/net-connector/connectortest"
	"github.com/gatework/net-connector/terminal"
	"github.com/gatework/netops/v2/failure"
)

func TestSharedLimiter(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name             string
		total, perDevice int
		other            string
	}{
		{"mapped", 2, 1, "::ffff:192.0.2.10"},
		{"all devices", 1, 0, "192.0.2.11"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			// Advance the deadline only once the wait is blocked. A busy
			// host can otherwise expire 25ms before Detect reaches the limiter.
			synctest.Test(t, func(t *testing.T) {
				l, err := connector.NewLimiter(tc.total, tc.perDevice)
				if err != nil {
					t.Fatal(err)
				}
				ctx := connector.WithLimiter(t.Context(), l)
				ctx = connector.WithLimiter(ctx, new(connector.Limiter)) // cannot reset the outer limit
				first, err := connector.NewDialer(options(t, connectortest.NewDialer(t, append(slices.Clone(h3cLogin), connectortest.Hangup("quit\n")))))
				if err != nil {
					t.Fatal(err)
				}
				s, err := first.Dial(ctx, dev("h3c"))
				if err != nil {
					t.Fatal(err)
				}
				defer s.Close()
				other, err := connector.NewDialer(options(t, refusing{failure.CodeUnreachable}))
				if err != nil {
					t.Fatal(err)
				}
				target := dev("h3c")
				target.Mgmt = netip.MustParseAddr(tc.other)
				for _, detect := range []bool{false, true} {
					wait, cancel := context.WithTimeout(ctx, 25*time.Millisecond)
					if detect {
						_, err = other.Detect(wait, target)
					} else {
						_, err = other.Dial(wait, target)
					}
					cancel()
					if code(err) != failure.CodeBusy || !errors.Is(err, context.DeadlineExceeded) {
						t.Fatalf("detect %t bypassed shared limit: %v", detect, err)
					}
				}
				if err := s.Close(); err != nil {
					t.Fatal(err)
				}
				next, cancel := context.WithTimeout(ctx, time.Second)
				defer cancel()
				for range 3 {
					if _, err := other.Dial(next, target); code(err) != failure.CodeUnreachable {
						t.Fatalf("failed dial retained slot: %v", err)
					}
				}
			})
		})
	}
}

func TestFileConnectionDoesNotWaitOnOwnSlot(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name                    string
		local, total, perDevice int
		want                    failure.Code
	}{
		{"local", 1, 2, 2, failure.CodeBusy},
		{"total", 2, 1, 2, failure.CodeBusy},
		{"per_device", 2, 2, 1, failure.CodeBusy},
		{"spare", 2, 2, 2, failure.CodeUnset},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := &fetching{Dialer: connectortest.NewDialer(t, append(slices.Clone(h3cLogin), connectortest.Hangup("quit\n"))), data: "configuration"}
			o := options(t, f)
			o.PerDevice = tc.local
			l, err := connector.NewLimiter(tc.total, tc.perDevice)
			if err != nil {
				t.Fatal(err)
			}
			d, err := connector.NewDialer(o)
			if err != nil {
				t.Fatal(err)
			}
			s, err := d.Dial(connector.WithLimiter(t.Context(), l), dev("h3c"))
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			// A caller can supply a different context for the file operation.
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			for range 2 {
				b, err := s.Backup(ctx, connector.BackupOptions{Via: connector.ViaSFTP, Path: "startup.cfg"})
				if ctx.Err() != nil || code(err) != tc.want || (b.Received != nil) != (tc.want == failure.CodeUnset) || (f.path != "") != (tc.want == failure.CodeUnset) {
					t.Fatalf("fetch: %v, path %q, receipt %v", err, f.path, b.Received)
				}
			}
		})
	}
}

func TestPeerDisconnectRetiresAfterFlight(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, final string }{{"buffered", "display clock\r\n12:34:56\r\n<core-1>"}, {"unanswered", ""}} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			final := step{Want: "display clock\n", Send: tc.final, Close: true}
			end := append(slices.Clone(h3cLogin), final)
			next := append(slices.Clone(h3cLogin), connectortest.Hangup("quit\n"))
			o := options(t, connectortest.NewDialer(t, end, next))
			o.PerDevice = 1
			closed := make(chan struct{}, 2)
			o.Observe = func(_ context.Context, e connector.Event) {
				if e.Kind == connector.SessionClosed {
					closed <- struct{}{}
				}
			}
			d, err := connector.NewDialer(o)
			if err != nil {
				t.Fatal(err)
			}
			l, err := connector.NewLimiter(1, 1)
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(connector.WithLimiter(t.Context(), l), 2*time.Second)
			defer cancel()
			first, err := d.Dial(ctx, dev("h3c"))
			if err != nil {
				t.Fatal(err)
			}
			defer first.Close()
			r, err := first.Run(ctx, terminal.Command{Text: "display clock"})
			if !r.Sent || r.Written != len(final.Want) || (tc.final == "") != (err != nil) || tc.final != "" && r.Text() != "12:34:56" {
				t.Fatalf("last reply: %+v, err=%v", r, err)
			}
			// No explicit Close: a disconnected session must return both slots.
			select {
			case <-closed:
			case <-ctx.Done():
				t.Fatal("disconnected session kept its slots")
			}
			second, err := d.Dial(ctx, dev("h3c"))
			if err != nil {
				t.Fatal(err)
			}
			if err := first.Close(); err != nil {
				t.Fatal(err)
			}
			if err := second.Close(); err != nil {
				t.Fatal(err)
			}
			if len(closed) != 1 {
				t.Fatal("duplicate close")
			}
		})
	}
}

func TestIdleDisconnectRetainsCloseEvidence(t *testing.T) {
	t.Parallel()
	stream, _ := connectortest.Start(t, h3cLogin...)
	transportErr, sinkErr := errors.New("transport fault"), errors.New("recording fault")
	o := options(t, closeFaultDialer{emptyTransport{stream}, transportErr})
	o.Recorder = func(string) (terminal.Recording, error) { return closeFaultSink{sinkErr}, nil }
	closed := make(chan connector.Event, 1)
	o.Observe = func(_ context.Context, ev connector.Event) {
		if ev.Kind == connector.SessionClosed {
			closed <- ev
		}
	}
	d, err := connector.NewDialer(o)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(connector.WithCorrelationID(t.Context(), "request-1"), 2*time.Second)
	defer cancel()
	s, err := d.Dial(ctx, dev("h3c"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := stream.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case ev := <-closed:
		if ev.CorrelationID != "request-1" || ev.ParentID != 0 || ev.Code != failure.CodeClosed {
			t.Fatalf("unexpected close event: %+v", ev)
		}
	case <-ctx.Done():
		t.Fatal("idle session was not retired")
	}
	for range 2 {
		if err := s.CloseContext(ctx); !errors.Is(err, transportErr) || !errors.Is(err, sinkErr) {
			t.Fatalf("lost close error: %v", err)
		}
	}
}
