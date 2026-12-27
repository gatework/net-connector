package connector_test

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/gatework/expect"
	"github.com/gatework/net-connector/connectortest"
	"github.com/gatework/net-connector/transport"

	"github.com/gatework/net-connector/connector"
	"github.com/gatework/netops/v2/budget"
	"github.com/gatework/netops/v2/failure"
)

func TestCollectionBudget(t *testing.T) {
	t.Run("context", func(t *testing.T) { testCollectionBudget(t, true) })
	t.Run("argument", func(t *testing.T) { testCollectionBudget(t, false) })
}

func testCollectionBudget(t *testing.T, inContext bool) {
	t.Helper()
	script := []step{
		send("<ac-1>"),
		reply("screen-length disable\n", "screen-length disable\r\n<ac-1>"),
		reply("display wlan client\n", "display wlan client\r\nTotal number of clients: 0\r\n<ac-1>"),
	}
	err := open(t, "h3c_wireless", script, func(ctx context.Context, s *connector.Session) error {
		b, err := budget.New(budget.Limits{Device: 2048})
		if err != nil {
			return err
		}
		arg := b
		if inContext {
			ctx = budget.WithContext(ctx, b)
			arg = nil
		}
		got, err := s.Collect(ctx, []string{"display wlan client"}, arg)
		if err != nil || len(got.Outputs) != 1 {
			t.Fatalf("first capture: %v", err)
		}
		left := b.Remaining(s.Device().Mgmt)
		if left != 2048-int64(len(got.Outputs[0].Raw)) || left == 2048 {
			t.Fatalf("missing debit: %d", left)
		}
		if err = b.Charge(ctx, s.Device().Mgmt, left); err != nil {
			return err
		}
		got, err = s.Collect(ctx, []string{"display wlan client"}, arg)
		if code(err) != failure.CodeLimit || len(got.Outputs) != 0 {
			t.Fatalf("exhausted budget sent another command: %v", err)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestPreparationAndDetectionShareBudget(t *testing.T) {
	t.Parallel()
	t.Run("banner, driver and site preparation", func(t *testing.T) {
		t.Parallel()
		script := []step{
			send("banner\r\n<core-1>"),
			reply("screen-length disable\n", "screen-length disable\r\n<core-1>"),
			reply("display clock\n", "display clock\r\n12:00 UTC\r\n<core-1>"),
			connectortest.Hangup("quit\n"),
		}
		o := options(t, connectortest.NewDialer(t, script))
		o.Preparation = map[string][]string{"h3c": {"display clock"}}
		d, err := connector.NewDialer(o)
		if err != nil {
			t.Fatal(err)
		}
		b, err := budget.New(budget.Limits{Device: 256, InFlight: 128})
		if err != nil {
			t.Fatal(err)
		}
		host := dev("h3c")
		ctx := budget.WithContext(t.Context(), b)
		op, closeErr := d.Open(ctx, host, func(ctx context.Context, s *connector.Session) error {
			left := b.Remaining(host.Mgmt)
			if left >= 256-int64(len("banner"+"screen-length disable"+"display clock"+"12:00 UTC")) {
				t.Errorf("missing setup charges: %d", left)
			}
			if err := b.Charge(ctx, host.Mgmt, left); err != nil {
				return err
			}
			other, _ := budget.New(budget.Limits{})
			_, err := s.Collect(ctx, []string{"display clock"}, other)
			return err
		})
		if code(op) != failure.CodeLimit || closeErr != nil {
			t.Fatal(op, closeErr)
		}
	})
	t.Run("detection", func(t *testing.T) {
		t.Parallel()
		script := []step{
			send("box#"),
			reply("display version\n", "display version\r\n% Invalid input\r\nbox#"),
			reply("show version\n", strings.Repeat("\x1b[0m", 80)+"box#"),
		}
		d := dialer(t, script)
		b, err := budget.New(budget.Limits{Device: 128})
		if err != nil {
			t.Fatal(err)
		}
		host := dev("")
		platform, err := d.Detect(budget.WithContext(t.Context(), b), host)
		if code(err) != failure.CodeLimit || !errors.Is(err, expect.ErrBufferLimit) || platform != "" || b.Remaining(host.Mgmt) >= 128 {
			t.Fatalf("detect %q, %v remaining=%d", platform, err, b.Remaining(host.Mgmt))
		}
	})
}

func TestSFTPUsesAvailableBudgetWithoutWaiting(t *testing.T) {
	t.Parallel()
	script := append(slices.Clone(h3cLogin), connectortest.Hangup("quit\n"))
	f := &fetching{Dialer: connectortest.NewDialer(t, script), data: "config"}
	d, err := connector.NewDialer(options(t, f))
	if err != nil {
		t.Fatal(err)
	}
	op, closeErr := d.Open(t.Context(), dev("h3c"), func(ctx context.Context, s *connector.Session) error {
		b, err := budget.New(budget.Limits{Device: 8, InFlight: 8})
		if err != nil {
			return err
		}
		ctx, cancel := context.WithTimeout(budget.WithContext(ctx, b), time.Second)
		defer cancel()
		req := connector.BackupOptions{Via: connector.ViaSFTP, Path: "cfg"}
		_, release, err := b.Acquire(ctx, s.Device().Mgmt, 8)
		if err != nil {
			return err
		}
		_, err = s.Backup(ctx, req)
		release()
		if code(err) != failure.CodeBusy || ctx.Err() != nil || f.path != "" {
			t.Fatalf("busy SFTP %v", err)
		}
		r, err := s.Backup(ctx, req)
		if err != nil || r.Text != "config" || b.Remaining(s.Device().Mgmt) != 2 {
			t.Fatalf("SFTP %+v, %v", r, err)
		}
		r, err = s.Backup(ctx, req)
		if code(err) != failure.CodeLimit || r.Text != "" || r.Received != nil {
			t.Fatalf("oversize SFTP %+v, %v", r, err)
		}
		return nil
	})
	if op != nil || closeErr != nil {
		t.Fatal(op, closeErr)
	}
}

type loginWait struct{}

func (loginWait) Dial(ctx context.Context, _ transport.Target, _ transport.Auth, _ transport.Window) (transport.Connection, error) {
	<-ctx.Done()
	return transport.Connection{}, ctx.Err()
}

func TestLoginDeadlineCoversTransport(t *testing.T) {
	t.Parallel()
	o := options(t, loginWait{})
	o.LoginTimeout = 10 * time.Millisecond
	d, err := connector.NewDialer(o)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	if _, err := d.Dial(ctx, dev("h3c")); !errors.Is(err, context.DeadlineExceeded) || ctx.Err() != nil {
		t.Fatalf("login deadline: %v, outer: %v", err, ctx.Err())
	}
}
