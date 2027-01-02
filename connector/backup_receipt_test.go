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
	"github.com/gatework/net-connector/transfer"
	"github.com/gatework/net-connector/transport"
	"github.com/gatework/netops/v2/failure"
)

// The device can acknowledge its upload before the spool commit completes.
type delayedUpload struct {
	peer                netip.Addr
	file                string
	onDelivery          func()
	waits, cancels      int
	delivered, released bool
}

func (*delayedUpload) Address() string { return "192.0.2.9" }
func (u *delayedUpload) Reserve(_ string, peer netip.Addr) (transfer.Reservation, error) {
	u.peer, u.file = peer, "sw1-1.cfg"
	return u, nil
}
func (u *delayedUpload) File() string { return u.file }
func (u *delayedUpload) Cancel()      { u.cancels++ }
func (u *delayedUpload) Wait(context.Context) (transfer.Receipt, error) {
	u.waits++
	if u.released {
		return transfer.Receipt{}, context.Canceled
	}
	if u.waits == 1 {
		return transfer.Receipt{}, context.DeadlineExceeded
	}
	u.delivered = true
	if u.onDelivery != nil {
		u.onDelivery()
	}
	return transfer.Receipt{File: u.File(), Path: "spool", Peer: u.peer, Bytes: 19}, nil
}
func (u *delayedUpload) Release() error {
	if !u.delivered {
		u.released = true
	}
	return nil
}

func TestBackupCanSettleLateReceiptAfterClose(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name                  string
		abandon, deviceFailed bool
	}{
		{"wait", false, false},
		{"release", true, false},
		{"lost device confirmation", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r := &delayedUpload{}
			script := iosExport("19")
			if tc.deviceFailed {
				script[5] = reply("sw1-1.cfg\n", "\r\nsw1#")
				r.waits = 1 // Receipt has already been published.
			}
			d := tftpDialer(t, r, script)
			dev := dev("cisco_ios")
			dev.Name = "sw1"
			var b connector.Backup
			op, closeErr := d.Open(t.Context(), dev, func(ctx context.Context, s *connector.Session) error {
				var err error
				b, err = s.Backup(ctx, connector.BackupOptions{Via: connector.ViaTFTP})
				return err
			})
			if code(op) != failure.CodeUnconfirmed || closeErr != nil || b.Device == nil || b.Text != "" || b.Received != nil || r.cancels != 1 {
				t.Fatalf("lost device receipt, op=%v, close=%v, cancellations=%d", op, closeErr, r.cancels)
			}
			if tc.abandon {
				if err := b.ReleaseReceipt(); err != nil || !r.released {
					t.Fatalf("release: %v", err)
				}
				return
			}
			rec, err := b.WaitReceipt(t.Context())
			if err != nil || rec.Peer != dev.Mgmt || rec.Path != "spool" || b.Text != "" || b.Received != nil {
				t.Fatalf("settle: %+v, %v", rec, err)
			}
			if err := b.ReleaseReceipt(); err != nil || r.released {
				t.Fatal("deleted the caller's file after handoff")
			}
		})
	}
}

func TestBackupBindsReceiptToReservation(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name            string
		late, wrongPeer bool
	}{
		{"changed filename", false, false},
		{"late changed filename", true, false},
		{"late changed peer", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r := &delayedUpload{}
			if !tc.late {
				r.waits = 1
			}
			r.onDelivery = func() {
				// The device already received the original destination.
				if tc.wrongPeer {
					r.peer = r.peer.Next()
				} else {
					r.file = "sw1-2.cfg"
				}
			}
			d := tftpDialer(t, r, iosExport("19"))
			var b connector.Backup
			op, closeErr := d.Open(t.Context(), dev("cisco_ios"), func(ctx context.Context, s *connector.Session) error {
				var err error
				b, err = s.Backup(ctx, connector.BackupOptions{Via: connector.ViaTFTP})
				return err
			})
			want := "receipt_mismatch"
			if tc.late {
				want = "not_received"
			}
			if code(op) != failure.CodeUnconfirmed || failure.Reason(op) != want || closeErr != nil || b.Device == nil || b.Text != "" || (b.Received == nil) != tc.late {
				t.Fatalf("backup: %v, close: %v", op, closeErr)
			}
			got, err := b.WaitReceipt(t.Context())
			if code(err) != failure.CodeUnconfirmed || failure.Reason(err) != "receipt_mismatch" || got.Path != "spool" {
				t.Fatalf("receipt: %+v, %v", got, err)
			}
			if err := b.ReleaseReceipt(); err != nil || r.released {
				t.Fatal("caller lost ownership of the file")
			}
		})
	}
}

func TestBackupInterruptedAfterReceipt(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		cause error
		want  failure.Code
	}{
		{"cancel", context.Canceled, failure.CodeCancelled},
		{"deadline", context.DeadlineExceeded, failure.CodeTimeout},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				r := &delayedUpload{waits: 1}
				d := tftpDialer(t, r, iosExport("19"))
				op, closeErr := d.Open(t.Context(), dev("cisco_ios"), func(ctx context.Context, s *connector.Session) error {
					ctx, cancel := context.WithTimeout(ctx, time.Minute)
					defer cancel()
					r.onDelivery = cancel
					if tc.want == failure.CodeTimeout {
						r.onDelivery = func() { <-ctx.Done() }
					}
					b, err := s.Backup(ctx, connector.BackupOptions{Via: connector.ViaTFTP})
					if b.Device == nil || b.Received == nil || b.Text != "" {
						t.Fatal("interrupted read should retain both receipts and no content")
					}
					return err
				})
				if code(op) != tc.want || !errors.Is(op, tc.cause) || closeErr != nil {
					t.Fatalf("backup: %v, close: %v", op, closeErr)
				}
			})
		})
	}
}

func TestBackupRejectsMissingRoute(t *testing.T) {
	t.Parallel()
	script := append(slices.Clone(h3cLogin), connectortest.Hangup("quit\n"))
	primary := &fetching{data: "must not be fetched"}
	failed := struct {
		refusing
		transport.Fetcher
	}{refusing{failure.CodeUnreachable}, primary}
	route := transport.Fallback{Primary: failed, Secondary: connectortest.NewDialer(t, script)}
	d, err := connector.NewDialer(options(t, route))
	if err != nil {
		t.Fatal(err)
	}
	op, closeErr := d.Open(t.Context(), dev("h3c"), func(ctx context.Context, s *connector.Session) error {
		_, err := s.Backup(ctx, connector.BackupOptions{Via: connector.ViaSFTP, Path: "config"})
		return err
	})
	if code(op) != failure.CodeUnsupported || failure.Reason(op) != "no_sftp_transport" || primary.path != "" || closeErr != nil {
		t.Fatalf("backup=%v, close=%v", op, closeErr)
	}
}

func TestUnsuccessfulSaveReceipt(t *testing.T) {
	t.Parallel()
	const save = "save force\n"
	for _, tc := range []struct {
		name   string
		tail   []step
		status connector.StageStatus
	}{
		{"denied", []step{connectortest.Hangup("quit\n")}, connector.StageNotAttempted},
		{"unconfirmed", []step{reply(save, "save force\r\n<core-1>"), connectortest.Hangup("quit\n")}, connector.StageUnconfirmed},
		{"connection lost", []step{connectortest.Hangup(save)}, connector.StageUnanswered},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			script := slices.Concat(h3cLogin, tc.tail)
			f := &fetching{Dialer: connectortest.NewDialer(t, script), data: "unused"}
			opts := options(t, f)
			if tc.status == connector.StageNotAttempted {
				opts.Policies = []connector.Policy{func(_ context.Context, c connector.Check) error {
					if c.Op == connector.OpSave && c.Phase == connector.CheckPlan {
						return failure.New(failure.CodeInvalid, "test veto")
					}
					return nil
				}}
			}
			d, err := connector.NewDialer(opts)
			if err != nil {
				t.Fatal(err)
			}
			op, closeErr := d.Open(t.Context(), dev("h3c"), func(ctx context.Context, s *connector.Session) error {
				b, err := s.Save(ctx)
				sent := tc.status != connector.StageNotAttempted
				if b.Attempted != sent || b.Sent != sent || b.Confirmed || b.StartupVerified || b.Uncertain != sent {
					t.Errorf("save evidence=%+v, want %s", b, tc.status)
				}
				return err
			})
			if op == nil || closeErr != nil || f.path != "" {
				t.Fatalf("save=%v, close=%v, path=%s", op, closeErr, f.path)
			}
		})
	}
}

// A fixed-name receiver can return an unusable reservation after the upload
// has already entered commit. Cancel alone cannot dispose of that file.
type wrongFixedUpload struct{ delayedUpload }

func (u *wrongFixedUpload) ReserveFile(name string, peer netip.Addr) (transfer.Reservation, error) {
	return u.Reserve(name, peer)
}

func TestBackupReleasesMismatchedFixedReservation(t *testing.T) {
	t.Parallel()
	r := &wrongFixedUpload{}
	script := []step{send("admin@s1>"), reply("set cli pager off\n", "\r\nadmin@s1>")}
	d := tftpDialer(t, r, append(script, bye(t, "palo_alto")...))
	op, closeErr := d.Open(t.Context(), dev("palo_alto"), func(ctx context.Context, s *connector.Session) error {
		_, err := s.Backup(ctx, connector.BackupOptions{Via: connector.ViaTFTP})
		return err
	})
	if code(op) != failure.CodeInvalid || failure.Reason(op) != "reservation_mismatch" || closeErr != nil {
		t.Fatalf("backup=%v, close=%v", op, closeErr)
	}
	if r.cancels != 1 || !r.released || r.waits != 0 {
		t.Fatalf("cancels=%d, released=%t, waits=%d", r.cancels, r.released, r.waits)
	}
}
