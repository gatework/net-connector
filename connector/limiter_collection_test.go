package connector_test

import (
	"context"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gatework/net-connector/bootstrap"
	"github.com/gatework/net-connector/connector"
	"github.com/gatework/net-connector/connectortest"
)

func TestCollectionCommandConcurrency(t *testing.T) {
	t.Parallel()
	const workers = 50
	for _, tc := range []struct {
		name   string
		want   int
		limits func(context.Context, *testing.T) (context.Context, error)
	}{
		// A 256 MiB in-flight budget admits four default 64 MiB exchanges.
		{"default", 4, func(ctx context.Context, _ *testing.T) (context.Context, error) {
			return new(bootstrap.ServiceLimits).Local(ctx)
		}},
		{"outer service budget", 4, func(ctx context.Context, t *testing.T) (context.Context, error) {
			t.Helper()
			ctx, cancel, err := new(bootstrap.ServiceLimits).Request(ctx)
			if err != nil {
				return nil, err
			}
			t.Cleanup(cancel)
			return bootstrap.LocalCollection(ctx, workers)
		}},
		{"outer session limit", 3, func(ctx context.Context, _ *testing.T) (context.Context, error) {
			pool, err := connector.NewLimiter(3, 2)
			if err != nil {
				return nil, err
			}
			return bootstrap.LocalCollection(connector.WithLimiter(ctx, pool), workers)
		}},
		{"collection", workers, func(ctx context.Context, _ *testing.T) (context.Context, error) {
			return bootstrap.LocalCollection(ctx, workers)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				ctx, err := tc.limits(t.Context(), t)
				if err != nil {
					t.Fatal(err)
				}
				sent := commandsInFlight(ctx, t, workers)
				if sent != tc.want {
					t.Errorf("commands in flight = %d, want %d", sent, tc.want)
				}
			})
		})
	}
}

func commandsInFlight(ctx context.Context, t *testing.T, workers int) int {
	t.Helper()
	count, wait := startCommands(ctx, t, workers)
	// Let login and preparation settle in virtual time. None of
	// the peers can have replied to the command at this point.
	time.Sleep(time.Second)
	synctest.Wait()
	sent := count()
	wait()
	return sent
}

func startCommands(ctx context.Context, t *testing.T, workers int) (count func() int, wait func()) {
	t.Helper()
	return startCommandsAt(ctx, t, workers, netip.MustParseAddr("192.0.2.1"))
}

func startCommandsAt(ctx context.Context, t *testing.T, workers int, addr netip.Addr) (count func() int, wait func()) {
	t.Helper()
	const cmd = "display clock"
	script := append(slices.Clone(h3cLogin),
		step{Want: cmd + "\n", Wait: 2 * time.Second, Send: "display clock\r\n12:00:00\r\n<core-1>"},
		connectortest.Hangup("quit\n"))
	peers := make([]*connectortest.Device, workers)
	var group sync.WaitGroup
	for i := range peers {
		stream, peer := connectortest.Start(t, script...)
		peers[i] = peer
		o := options(t, emptyTransport{stream})
		o.Timeout = time.Minute
		d, err := connector.NewDialer(o)
		if err != nil {
			t.Fatal(err)
		}
		target := dev("h3c")
		target.Mgmt, target.ID = addr, addr.String()
		addr = addr.Next()
		group.Go(func() {
			op, closeErr := d.Open(ctx, target, func(ctx context.Context, s *connector.Session) error {
				_, err := s.Show(ctx, cmd)
				return err
			})
			if op != nil || closeErr != nil {
				t.Errorf("device %d: command %v, close %v", i, op, closeErr)
			}
		})
	}
	return func() int {
		sent := 0
		for _, peer := range peers {
			if strings.HasSuffix(peer.Received(), cmd+"\n") {
				sent++
			}
		}
		return sent
	}, group.Wait
}

func TestServicePoolAcrossRequests(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name            string
		sharedAddresses bool
		want            int
	}{
		{"global", false, 16},
		{"per-address", true, 6},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				var service bootstrap.ServiceLimits
				var count []func() int
				var wait []func()
				addr := netip.MustParseAddr("192.0.2.1")
				// Six requests share a pool but have independent raw budgets.
				// Three commands per request fit the smaller exchange budget.
				for range 6 {
					ctx, cancel, err := service.Request(t.Context())
					if err != nil {
						t.Fatal(err)
					}
					defer cancel()
					ctx, err = bootstrap.LocalCollection(ctx, 50)
					if err != nil {
						t.Fatal(err)
					}
					peers, done := startCommandsAt(ctx, t, 3, addr)
					count, wait = append(count, peers), append(wait, done)
					if !tt.sharedAddresses {
						addr = addr.Next().Next().Next()
					}
				}
				time.Sleep(time.Second)
				synctest.Wait()
				var total int
				for _, peers := range count {
					total += peers()
				}
				if total != tt.want {
					t.Errorf("shared pool sent %d commands, want %d", total, tt.want)
				}
				for _, done := range wait {
					done()
				}
			})
		})
	}
}
