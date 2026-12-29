package connector_test

import (
	"context"
	"encoding/json"
	"net/netip"
	"os"
	"os/exec"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/gatework/net-connector/bootstrap"
	"github.com/gatework/net-connector/connector"
	"github.com/gatework/net-connector/connectortest"
	"github.com/gatework/netops/v2/admission"
	"github.com/gatework/netops/v2/failure"
)

const childQuota = "GATEWORK_TEST_COLLECTION_CHILD"

type cohort struct {
	Config  admission.Config
	Devices int
}

// Each process runs its own dialer and peer scripts. A peer consumes the
// command but never replies, so all commands remain in flight until cancelled.
func runCohort(t *testing.T, raw string) {
	t.Helper()
	var group cohort
	if err := json.Unmarshal([]byte(raw), &group); err != nil {
		t.Fatal(err)
	}
	ctx, finish, err := admission.Begin(t.Context(), group.Config)
	if err != nil {
		t.Fatal(err)
	}
	defer finish()
	ctx, err = bootstrap.LocalCollection(ctx, group.Config.Parallel)
	if err != nil {
		t.Fatal(err)
	}
	const command = "display clock"
	scripts := make([][]step, group.Devices)
	for i := range scripts {
		scripts[i] = append(slices.Clone(h3cLogin), step{Want: command + "\n"})
	}
	opts := options(t, connectortest.NewDialer(t, scripts...))
	opts.Timeout = 2 * time.Minute
	dialer, err := connector.NewDialer(opts)
	if err != nil {
		t.Fatal(err)
	}
	addr := netip.MustParseAddr("192.0.2.1")
	var wg sync.WaitGroup
	for range group.Devices {
		target := dev("h3c")
		target.Mgmt, target.ID = addr, addr.String()
		addr = addr.Next()
		wg.Go(func() {
			op, closeErr := dialer.Open(ctx, target, func(ctx context.Context, session *connector.Session) error {
				_, err := session.Show(ctx, command)
				return err
			})
			if !failure.Cancelled(op) || closeErr != nil {
				t.Errorf("expected cancellation and clean close, got %v, %v", op, closeErr)
			}
		})
	}
	wg.Wait()
}

type processJob struct {
	cmd *exec.Cmd
	id  string
	dir string
}

func startCohort(ctx context.Context, t *testing.T, cfg cohort, active int) processJob {
	t.Helper()
	body, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestCrossProcessCollection$")
	cmd.Env = append(os.Environ(), childQuota+"="+string(body))
	cmd.Stdout, cmd.Stderr = os.Stderr, os.Stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if cmd.ProcessState == nil {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		}
	})
	tick := time.NewTicker(25 * time.Millisecond)
	defer tick.Stop()
	for {
		states, err := admission.List(ctx, cfg.Config.Dir)
		if err != nil {
			t.Fatal(err)
		}
		for _, s := range states {
			if s.Publication != cfg.Config.Publication {
				continue
			}
			if s.State != "running" || s.Peak > active {
				t.Fatalf("cohort failed or exceeded quota: %+v", s)
			}
			if s.InFlight == active && s.Online == active && s.Active == active && s.Waiting == cfg.Devices-active {
				t.Logf("pid=%d %s active=%d in_flight=%d waiting=%d", cmd.Process.Pid, s.Publication, s.Active, s.InFlight, s.Waiting)
				return processJob{cmd: cmd, id: s.JobID, dir: cfg.Config.Dir}
			}
		}
		select {
		case <-tick.C:
		case <-ctx.Done():
			t.Fatalf("waiting for %s: %v, jobs=%+v", cfg.Config.Publication, ctx.Err(), states)
		}
	}
}

func (job processJob) checkStopped(t *testing.T, state string) {
	t.Helper()
	err := job.cmd.Wait()
	if (err == nil) != (state == "cancelled") {
		t.Fatalf("child %s %s: %v", job.id, state, err)
	}
	s, err := admission.Show(t.Context(), job.dir, job.id)
	if err != nil || s.State != state || s.Active+s.Waiting+s.Online+s.InFlight+s.Persisting != 0 {
		t.Fatalf("child did not return capacity: %+v, %v", s, err)
	}
}

func TestCrossProcessCollection(t *testing.T) {
	t.Parallel()
	if raw := os.Getenv(childQuota); raw != "" {
		runCohort(t, raw)
		return
	}
	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	defer cancel()
	dir := t.TempDir()
	start := func(module, name string, normal, parallel, n, active int) processJob {
		t.Helper()
		return startCohort(ctx, t, cohort{Config: admission.Config{
			Dir: dir, Module: module, Publication: name,
			MaxParallel: 50, ModuleParallel: normal, Parallel: parallel,
		}, Devices: n}, active)
	}
	fabric := start("fabric", "fabric", 20, 20, 20, 20)
	base := start("wireless", "wireless", 10, 10, 10, 10)
	wait := start("wireless", "wireless-wait", 10, 10, 1, 0)
	extra := start("wireless", "wireless-extra", 10, 15, 6, 5)
	swtele := start("swtele", "swtele", 50, 50, 16, 15)
	checkTotal(ctx, t, dir)
	// Interrupt a live owner; the blocked 16th Swtele command should take
	// its place while Wireless is still blocked on its own module limit.
	if err := fabric.cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	fabric.checkStopped(t, "interrupted")
	waitForSlot(ctx, t, swtele)
	for _, job := range []processJob{wait, extra, swtele} {
		if err := admission.Cancel(ctx, dir, job.id); err != nil {
			t.Fatal(err)
		}
	}
	for _, job := range []processJob{wait, extra, swtele} {
		job.checkStopped(t, "cancelled")
	}
	if err := admission.Cancel(ctx, dir, base.id); err != nil {
		t.Fatal(err)
	}
	base.checkStopped(t, "cancelled")
}

func checkTotal(ctx context.Context, t *testing.T, dir string) {
	t.Helper()
	states, err := admission.List(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	var active, inFlight, waiting int
	for _, s := range states {
		active += s.Active
		inFlight += s.InFlight
		waiting += s.Waiting
	}
	if len(states) != 5 || active != 50 || inFlight != 50 || waiting != 3 {
		t.Fatalf("process quota mismatch: %+v", states)
	}
	for _, change := range []struct {
		max, module int
		reason      string
	}{{51, 10, "environment_limit_conflict"}, {50, 11, "module_limit_conflict"}} {
		_, finish, err := admission.Begin(ctx, admission.Config{Dir: dir, Module: "wireless", MaxParallel: change.max, ModuleParallel: change.module, Parallel: 15})
		if err == nil {
			finish()
		}
		if failure.Reason(err) != change.reason {
			t.Fatalf("policy drift: want %s, got %v", change.reason, err)
		}
	}
	t.Logf("processes=%d active=%d in_flight=%d waiting=%d", len(states), active, inFlight, waiting)
}

func waitForSlot(ctx context.Context, t *testing.T, job processJob) {
	t.Helper()
	tick := time.NewTicker(25 * time.Millisecond)
	defer tick.Stop()
	for {
		s, err := admission.Show(ctx, job.dir, job.id)
		if err != nil {
			t.Fatal(err)
		}
		if s.Active == 16 && s.InFlight == 16 && s.Waiting == 0 {
			t.Logf("after crash: pid=%d active=%d in_flight=%d", job.cmd.Process.Pid, s.Active, s.InFlight)
			return
		}
		select {
		case <-tick.C:
		case <-ctx.Done():
			t.Fatalf("lost slot after owner crash: %v", ctx.Err())
		}
	}
}
