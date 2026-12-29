package connector_test

import (
	"context"
	"errors"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gatework/net-connector/bootstrap"
	"github.com/gatework/net-connector/connector"
	"github.com/gatework/net-connector/connectortest"
	"github.com/gatework/netops/v2/admission"
	"github.com/gatework/netops/v2/cache"
)

func TestCollectionLiveCounters(t *testing.T) {
	t.Parallel()
	const workers = 50
	for _, test := range []struct {
		name    string
		limit   int
		service bool
		want    int
	}{
		{"foreground", 50, false, 50}, {"module", 10, false, 10}, {"outer budget", 50, true, 4},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			synctest.Test(t, func(t *testing.T) {
				ctx, finish, err := admission.Begin(t.Context(), admission.Config{Dir: dir, Module: "swtele", ModuleParallel: test.limit, Parallel: test.limit, MaxParallel: 50})
				if err != nil {
					t.Fatal(err)
				}
				defer finish()
				if test.service {
					ctx, err = new(bootstrap.ServiceLimits).Local(ctx)
					if err != nil {
						t.Fatal(err)
					}
				}
				ctx, err = bootstrap.LocalCollection(ctx, workers)
				if err != nil {
					t.Fatal(err)
				}
				sent := commandsInFlight(ctx, t, workers)
				s, _ := admission.Current(ctx)
				if sent != test.want || s.PeakInFlight != test.want || s.Active != 0 || s.Online != 0 || s.InFlight != 0 || s.Waiting != 0 || s.Peak > test.limit || s.Commands < workers {
					t.Errorf("peer writes %d, counters %+v", sent, s)
				}
			})
		})
	}
}

func TestDeviceDeadlineIncludesQueue(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	synctest.Test(t, func(t *testing.T) {
		ctx, finish, err := admission.Begin(t.Context(), admission.Config{Dir: dir, Module: "fabric", Publication: "fabric", ModuleParallel: 1, Parallel: 1, MaxParallel: 1, DeviceTimeout: time.Second})
		if err != nil {
			t.Fatal(err)
		}
		defer finish()
		ctx, flush, err := admission.Refresh(ctx, time.Minute, true)
		if err != nil {
			t.Fatal(err)
		}
		defer flush()
		p, err := admission.Acquire(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer p.Release()
		d, err := connector.NewDialer(options(t, emptyTransport{}))
		if err != nil {
			t.Fatal(err)
		}
		start := time.Now()
		_, err = d.Dial(ctx, dev("h3c"))
		if !errors.Is(err, context.DeadlineExceeded) || time.Since(start) != time.Second {
			t.Error("queue escaped device deadline", err, time.Since(start))
		}
		s, _ := admission.Current(ctx)
		if s.Commands != 0 || s.Online != 0 || s.Waiting != 0 || s.Active != 1 {
			t.Errorf("queued login was counted as live: %+v", s)
		}
		key := cache.DeviceKey(dev("h3c"), "")
		if last, _ := admission.RetryFailure(ctx, key); !last.IsZero() {
			t.Fatal("queue timeout created a device failure", last)
		}
		p.Release()
		if _, err := d.Dial(ctx, dev("h3c")); err == nil {
			t.Fatal("invalid transport unexpectedly succeeded")
		}
		last, _ := admission.RetryFailure(ctx, key)
		if last.IsZero() {
			t.Fatal("transport failure missing")
		}
		time.Sleep(time.Second)
		if _, err := d.Dial(ctx, dev("h3c")); err == nil {
			t.Fatal("retry during backoff succeeded")
		}
		if again, _ := admission.RetryFailure(ctx, key); !last.Equal(again) {
			t.Fatal("rejection renewed device backoff")
		}
	})
}

func TestSharedEnvironmentLiveCommands(t *testing.T) {
	t.Parallel()
	dir, isolated := t.TempDir(), t.TempDir()
	synctest.Test(t, func(t *testing.T) {
		type command struct {
			name         string
			ctx          context.Context
			count        func() int
			wait, finish func()
			want         int
		}
		var commands []command
		launch := func(root, module string, normal, explicit, n, want int) {
			ctx, finish, err := admission.Begin(t.Context(), admission.Config{Dir: root, Module: module, ModuleParallel: normal, Parallel: explicit, MaxParallel: 50})
			if err != nil {
				t.Fatal(err)
			}
			ctx, err = bootstrap.LocalCollection(ctx, explicit)
			if err != nil {
				finish()
				t.Fatal(err)
			}
			count, wait := startCommands(ctx, t, n)
			commands = append(commands, command{module, ctx, count, wait, finish, want})
			// The next cohort starts only after this one has reached its limit.
			time.Sleep(200 * time.Millisecond)
			synctest.Wait()
		}
		launch(dir, "fabric", 20, 20, 21, 20)
		launch(dir, "wireless", 10, 10, 11, 10)
		launch(dir, "wireless", 10, 15, 6, 5)
		launch(dir, "swtele", 50, 50, 21, 15)
		launch(isolated, "fabric", 20, 20, 20, 20)
		total := 0
		for i, cmd := range commands {
			s, _ := admission.Current(cmd.ctx)
			sent := cmd.count()
			if sent != cmd.want || s.Active != sent || s.InFlight != sent || s.Online != sent {
				t.Errorf("%s: peers=%d want=%d counters=%+v", cmd.name, sent, cmd.want, s)
			}
			if i < len(commands)-1 {
				total += sent
			}
		}
		if total != 50 {
			t.Errorf("simultaneous peer commands=%d", total)
		}
		for _, cmd := range commands {
			cmd.wait()
			cmd.finish()
			s, _ := admission.Current(cmd.ctx)
			if s.Active+s.Online+s.InFlight+s.Waiting != 0 {
				t.Errorf("leaked permits: %+v", s)
			}
		}
	})
}

func TestCancelledJobStillLogsOut(t *testing.T) {
	t.Parallel()
	parent, cancel := context.WithCancel(t.Context())
	defer cancel()
	ctx, finish, err := admission.Begin(parent, admission.Config{
		Dir: t.TempDir(), Module: "wireless", ModuleParallel: 1, Parallel: 1, MaxParallel: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer finish()
	script := append(slices.Clone(h3cLogin), connectortest.Hangup("quit\n"))
	d := dialer(t, script)
	session, err := d.Dial(ctx, dev("h3c"))
	if err != nil {
		t.Fatal(err)
	}
	cancel()
	// The script requires an actual logout even after the caller cancels.
	if err := session.CloseContext(ctx); err != nil {
		t.Fatal(err)
	}
	cleanup, stop := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
	defer stop()
	if _, err := d.Dial(cleanup, dev("h3c")); !errors.Is(err, context.Canceled) {
		t.Fatalf("new login after cancellation: %v", err)
	}
	finish()
	s, _ := admission.Current(ctx)
	if s.State != "cancelled" || s.Peak != 1 || s.Active+s.Waiting+s.Online+s.InFlight != 0 {
		t.Fatalf("logout leaked capacity: %+v", s)
	}
}
