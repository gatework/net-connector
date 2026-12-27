package connector_test

import (
	"context"
	"errors"
	"io"
	"net/netip"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gatework/net-connector/connector"
	"github.com/gatework/net-connector/connectortest"
	"github.com/gatework/net-connector/transfer"
	"github.com/gatework/net-connector/transport"
	"github.com/gatework/netops/v2/device"
	"github.com/gatework/netops/v2/failure"
)

// Keep the CLI synchronized during the independent data transfer. Close
// must cancel the transfer, drain Backup and still log out exactly once.
type blockedFetcher struct {
	transport.Dialer
	started      chan struct{}
	ignoreCancel bool
}

func (f *blockedFetcher) Fetch(ctx context.Context, _ transport.Target, _ transport.Auth, _ string, w io.Writer, _ int64) (int64, error) {
	n, err := io.WriteString(w, "partial configuration")
	if err != nil {
		return int64(n), err
	}
	close(f.started)
	<-ctx.Done()
	if f.ignoreCancel {
		return int64(n), nil
	}
	return int64(n), transport.Classify("fetch", ctx.Err())
}

func TestSession_CloseCancelsFetch(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"reported", "ignored"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			script := append(slices.Clone(h3cLogin), connectortest.Hangup("quit\n"))
			f := &blockedFetcher{Dialer: connectortest.NewDialer(t, script), started: make(chan struct{}), ignoreCancel: mode == "ignored"}
			o := connector.BackupOptions{Via: connector.ViaSFTP, Path: "flash:/startup.cfg"}
			_, err := closeDuringBackup(t, options(t, f), dev("h3c"), o, f.started)
			if code(err) != failure.CodeCancelled {
				t.Errorf("interrupted fetch = %v", err)
			}
		})
	}
}

func TestSession_BackupConfirmsCompletedFetch(t *testing.T) {
	t.Parallel()
	script := append(slices.Clone(h3cLogin), connectortest.Hangup("quit\n"))
	f := &fetching{Dialer: connectortest.NewDialer(t, script), data: "complete configuration"}
	var log events
	opts := options(t, f)
	opts.Observe = log.Observe
	d, err := connector.NewDialer(opts)
	if err != nil {
		t.Fatal(err)
	}
	opErr, closeErr := d.Open(t.Context(), dev("h3c"), func(ctx context.Context, s *connector.Session) error {
		b, err := s.Backup(ctx, connector.BackupOptions{Via: connector.ViaSFTP, Path: "flash:/startup.cfg"})
		if b.Text != f.data || b.Received == nil {
			t.Error("complete download lacks content or receipt")
		}
		return err
	})
	if opErr != nil || closeErr != nil {
		t.Fatal(opErr, closeErr)
	}
	checkTransferShutdown(t, &log, connector.ViaSFTP, failure.CodeUnset)
}

type waitingUpload struct {
	started chan struct{}
	cancels atomic.Int32
}

func (*waitingUpload) Address() string { return "192.0.2.9" }

func (u *waitingUpload) Reserve(string, netip.Addr) (transfer.Reservation, error) {
	return u, nil
}

func (*waitingUpload) File() string { return "sw1-1.cfg" }
func (u *waitingUpload) Cancel()    { u.cancels.Add(1) }

func (u *waitingUpload) Wait(ctx context.Context) (transfer.Receipt, error) {
	close(u.started)
	<-ctx.Done()
	return transfer.Receipt{}, ctx.Err()
}

func TestSession_CloseCancelsReceiptWait(t *testing.T) {
	t.Parallel()
	u := &waitingUpload{started: make(chan struct{})}
	opts := options(t, connectortest.NewDialer(t, iosExport("19")))
	opts.Receiver = u
	dv := dev("cisco_ios")
	dv.Name = "sw1"
	b, err := closeDuringBackup(t, opts, dv, connector.BackupOptions{Via: connector.ViaTFTP}, u.started)
	if code(err) != failure.CodeUnconfirmed || failure.Reason(err) != "not_received" {
		t.Errorf("interrupted receipt wait = %v", err)
	}
	if b.Device == nil || b.Device.Values["bytes"] != "19" {
		t.Error("device evidence was lost while waiting for the server receipt")
	}
	if n := u.cancels.Load(); n != 1 {
		t.Errorf("reservation cancelled %d times", n)
	}
}

func closeDuringBackup(t *testing.T, opts connector.Options, dv device.Device, o connector.BackupOptions, started <-chan struct{}) (connector.Backup, error) {
	t.Helper()
	var log events
	opts.Observe, opts.PerDevice = log.Observe, 1
	if o.Via == connector.ViaSFTP {
		opts.PerDevice = 2 // CLI plus the independent transfer.
	}
	d, err := connector.NewDialer(opts)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	s, err := d.Dial(ctx, dv)
	if err != nil {
		t.Fatal(err)
	}
	type result struct {
		backup connector.Backup
		err    error
	}
	done := make(chan result, 1)
	go func() {
		b, err := s.Backup(ctx, o)
		done <- result{b, err}
	}()
	select {
	case <-started:
	case res := <-done:
		_ = s.Close()
		t.Fatalf("backup finished before reaching the transfer: %v", res.err)
	case <-ctx.Done():
		_ = s.Close()
		t.Fatal("backup did not reach the transfer")
	}
	closed := make(chan error, 1)
	go func() { closed <- s.Close() }()
	var res result
	select {
	case res = <-done:
	case <-ctx.Done():
		t.Fatal("Close did not interrupt the transfer")
	}
	select {
	case err := <-closed:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal("Close did not finish after cancelling the transfer")
	}
	if ctx.Err() != nil || !errors.Is(res.err, context.Canceled) {
		t.Fatalf("parent = %v, transfer = %v", ctx.Err(), res.err)
	}
	if b := res.backup; b.Via != o.Via || b.Text != "" || b.Binary != nil || b.Received != nil {
		t.Error("cancelled transfer returned an invalid or partial backup")
	}
	if err := s.Close(); err != nil || s.Healthy() {
		t.Fatalf("second Close = %v, healthy = %t", err, s.Healthy())
	}
	select {
	case <-s.Done():
	default:
		t.Error("session still live after Close")
	}
	checkTransferShutdown(t, &log, o.Via, code(res.err))
	return res.backup, res.err
}

func checkTransferShutdown(t *testing.T, log *events, via connector.Via, wantCode failure.Code) {
	t.Helper()
	log.mu.Lock()
	defer log.mu.Unlock()
	want := []connector.EventKind{connector.OperationStarted, connector.TransferStarted}
	if via == connector.ViaTFTP {
		want = append(want, connector.TransferReserved, connector.TransferWaiting)
	}
	want = append(want, connector.TransferFinished, connector.OperationFinished, connector.LogoutFinished, connector.SlotReleased, connector.SessionClosed)
	var got []connector.EventKind
	for _, e := range log.got {
		if !slices.Contains(want, e.Kind) || (e.Kind == connector.OperationStarted || e.Kind == connector.OperationFinished) && e.Op != connector.OpBackup {
			continue
		}
		if e.Via != via && e.Op == connector.OpBackup {
			t.Errorf("backup event %s reports %v, want %v", e.Kind, e.Via, via)
		}
		if e.Kind == connector.TransferFinished || e.Kind == connector.OperationFinished {
			if e.Confirmed != (wantCode == failure.CodeUnset) || e.Code != wantCode || e.Op != connector.OpBackup {
				t.Errorf("unexpected transfer completion: %+v", e)
			}
		}
		got = append(got, e.Kind)
	}
	if !slices.Equal(got, want) {
		t.Errorf("shutdown events = %v, want %v", got, want)
	}
}

func TestCloseAfterPeerDisconnectCancelsFetch(t *testing.T) {
	t.Parallel()
	stream, _ := connectortest.Start(t, h3cLogin...)
	f := &blockedFetcher{Dialer: emptyTransport{stream}, started: make(chan struct{})}
	d, err := connector.NewDialer(options(t, f))
	if err != nil {
		t.Fatal(err)
	}
	l, err := connector.NewLimiter(2, 2)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(connector.WithLimiter(t.Context(), l), 2*time.Second)
	defer cancel()
	s, err := d.Dial(ctx, dev("h3c"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	done := make(chan error, 1)
	go func() {
		_, err := s.Backup(ctx, connector.BackupOptions{Via: connector.ViaSFTP, Path: "startup.cfg"})
		done <- err
	}()
	select {
	case <-f.started:
	case <-ctx.Done():
		t.Fatal("fetch did not start")
	}
	if err := stream.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-s.Done():
	case <-ctx.Done():
		t.Fatal("CLI did not disconnect")
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if err := <-done; ctx.Err() != nil || !errors.Is(err, context.Canceled) {
		t.Fatalf("Close did not cancel file transfer: %v, parent = %v", err, ctx.Err())
	}
}
