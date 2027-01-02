package connector

import (
	"bytes"
	"context"
	"errors"
	"math"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/gatework/net-connector/driver"
	"github.com/gatework/net-connector/internal/extension"
	"github.com/gatework/net-connector/terminal"
	"github.com/gatework/net-connector/transfer"
	"github.com/gatework/netops/v2/budget"
	"github.com/gatework/netops/v2/failure"
	"github.com/gatework/netops/v2/store/disk"
)

// Via is how a backup reaches the operator.
type Via uint8

// Backup paths.
const (
	// ViaSession reads the configuration over the CLI session (Config).
	ViaSession Via = iota
	// ViaTFTP makes the device upload it to Options.Receiver.
	ViaTFTP
	// ViaSFTP pulls BackupOptions.Path from the device's SFTP server,
	// over a second connection of the session's SSH transport.
	ViaSFTP
)

func (v Via) String() string {
	switch v {
	case ViaTFTP:
		return "tftp"
	case ViaSFTP:
		return "sftp"
	case ViaSession:
		return "session"
	}
	return "unknown"
}

// BackupOptions configure Backup.
type BackupOptions struct {
	Via Via
	// VRF is the management VRF the device uploads through.
	VRF string
	// AnySource accepts the upload from any address, for devices that
	// source TFTP from an interface other than their management address.
	AnySource bool
	// Timeout bounds the wait for the server receipt after the device
	// reported the upload, or the whole SFTP pull; zero means one minute.
	Timeout time.Duration
	// Path is the device file ViaSFTP pulls, such as "flash:/startup.cfg";
	// required, since devices name their files differently.
	Path string
}

func (o BackupOptions) transferTimeout() time.Duration {
	if o.Timeout == 0 {
		return time.Minute
	}
	return o.Timeout
}

// Backup is one configuration backup with its evidence.
type Backup struct {
	Via Via `json:"via"`
	// Text is the configuration; empty when the uploaded file is not text
	// (for example a VRP .zip). TFTP keeps the file at Received.Path.
	Text string `json:"-"`
	// Binary holds the original bytes of a non-text SFTP backup.
	Binary []byte `json:"-"`
	// Device is the device's own transfer evidence (ViaTFTP).
	Device *terminal.Receipt `json:"device,omitempty"`
	// Received records the transfer evidence for TFTP and SFTP. The caller
	// owns any file at Received.Path and must remove it when done, even
	// when Backup returns a validation error.
	Received *transfer.Receipt `json:"received,omitempty"`

	pending      transfer.RecoverableReservation
	reservedFile string
	reservedPeer netip.Addr
}

// WaitReceipt retrieves receiver evidence after an interrupted TFTP backup,
// even after session close. A mismatched name or source returns the receipt
// with a receipt_mismatch error. The caller owns any file at the returned
// Path, including on mismatch.
// A receipt alone never confirms the backup or changes its original outcome.
// The pending handle is local to this result and is not serialized.
func (b Backup) WaitReceipt(ctx context.Context) (transfer.Receipt, error) {
	if b.Received != nil {
		return *b.Received, b.checkReceipt(*b.Received)
	}
	if b.pending == nil {
		return transfer.Receipt{}, failure.New(failure.CodeUnsupported, "connector: backup").Because("no_receipt")
	}
	got, err := b.pending.Wait(ctx)
	if err != nil {
		return got, err
	}
	return got, b.checkReceipt(got)
}

// ReleaseReceipt abandons unclaimed TFTP files, including a commit in
// progress. It is idempotent and leaves caller-owned files intact.
func (b Backup) ReleaseReceipt() error {
	if b.pending == nil {
		return nil
	}
	return b.pending.Release()
}

func (b Backup) checkReceipt(got transfer.Receipt) error {
	if b.reservedFile == "" {
		return nil // No local TFTP reservation, e.g. an SFTP receipt.
	}
	if got.File != b.reservedFile || b.reservedPeer.IsValid() && got.Peer.Unmap() != b.reservedPeer {
		return failure.New(failure.CodeUnconfirmed, "connector: backup").Because("receipt_mismatch")
	}
	return nil
}

// Backup reads the configuration, over the session or through a device
// upload whose arrival the receiver confirms. A TFTP backup succeeds only
// when the server received the reserved file from the device and, when
// the device reported a byte count, the counts agree. An empty upload
// or download cannot confirm a configuration backup. On TFTP failure,
// recover a late receipt with WaitReceipt or call ReleaseReceipt to
// abandon any unclaimed file.
func (s *Session) Backup(ctx context.Context, o BackupOptions) (result Backup, err error) {
	ctx, done, err := s.acquireOp(ctx, &operation{kind: OpBackup, via: o.Via}, false)
	if err != nil {
		return Backup{}, err
	}
	defer func() { done(err) }()

	if o.Timeout < 0 {
		return Backup{}, failure.New(failure.CodeInvalid, "connector: backup").Because("negative_timeout")
	}
	var b Backup
	err = s.op(ctx, OpBackup, nil, false, func(ctx context.Context) error {
		var err error
		s.emit(ctx, Event{Kind: TransferStarted})
		b, err = s.backup(ctx, o)
		ev := outcome(TransferFinished, err)
		ev.Confirmed = err == nil
		s.emit(ctx, ev)
		current(ctx).confirmed = ev.Confirmed
		return err
	})
	return b, err
}

func (s *Session) backup(ctx context.Context, o BackupOptions) (Backup, error) {
	switch o.Via {
	case ViaSession:
		text, _, err := s.configCapture(ctx)
		return Backup{Via: ViaSession, Text: text}, err
	case ViaSFTP:
		return s.pull(ctx, o)
	case ViaTFTP:
		return s.upload(ctx, o)
	default:
		return Backup{}, failure.New(failure.CodeInvalid, "connector: backup").Because("via")
	}
}

// After the last CLI reply, Close must interrupt a file download or
// receipt wait even if the terminal has already disconnected. Cover both
// possible orderings of the handoff and the start of Close.
func (s *Session) transferContext(ctx context.Context, o BackupOptions) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithTimeout(ctx, o.transferTimeout())
	s.gate.mu.Lock()
	s.gate.active.transfer = true
	closing := s.gate.closing.Load()
	s.gate.mu.Unlock()
	if closing {
		cancel()
	}
	return ctx, cancel
}

func (s *Session) upload(ctx context.Context, o BackupOptions) (Backup, error) {
	b := Backup{Via: ViaTFTP}
	if s.rcv == nil {
		return b, failure.New(failure.CodeInvalid, "connector: backup").Because("no_receiver")
	}
	if _, ok := driver.As[driver.Exporter](s.drv); !ok {
		return b, failure.New(failure.CodeUnsupported, "connector: backup")
	}
	peer := s.dev.Mgmt.Unmap()
	if o.AnySource {
		peer = netip.Addr{}
	}
	res, file, err := s.reserveUpload(peer)
	if err != nil {
		return b, err
	}
	b.reservedFile, b.reservedPeer = file, peer
	defer res.Cancel()
	b.pending, _ = res.(transfer.RecoverableReservation)
	s.emit(ctx, Event{Kind: TransferReserved})
	p, err := s.exportProcedure(driver.Export{Server: s.rcv.Address(), File: file, VRF: o.VRF})
	if err != nil {
		return b, err
	}
	plan, err := s.prepareProcedure(ctx, OpExport, p, false)
	if err != nil {
		return b, err
	}
	rec, err := s.runExport(ctx, plan, file)
	b.Device = &rec
	if err != nil {
		return b, err
	}
	wctx, cancel := s.transferContext(ctx, o)
	defer cancel()
	s.emit(wctx, Event{Kind: TransferWaiting})
	got, err := res.Wait(wctx)
	if err != nil {
		return b, failure.Wrap(failure.CodeUnconfirmed, "connector: backup", err).Because("not_received")
	}
	b.pending = nil
	b.Received = &got
	if err := b.checkReceipt(got); err != nil {
		return b, err
	}
	if got.Bytes > s.maxOutput {
		return b, failure.New(failure.CodeLimit, "connector: backup").Because("file_too_large")
	}
	if budget := budget.FromContext(ctx); budget != nil && got.Bytes > 0 {
		limit, release, err := budget.TryAcquire(ctx, s.dev.Mgmt, got.Bytes)
		if err != nil {
			return b, err
		}
		defer release()
		if got.Bytes > limit {
			return b, failure.New(failure.CodeLimit, "connector: backup").Because("output_budget")
		}
		if err := budget.Charge(ctx, s.dev.Mgmt, got.Bytes); err != nil {
			return b, err
		}
	}
	b.Text, err = readUpload(ctx, got, rec.Values)
	return b, err
}

// readUpload checks the bytes delivered to the caller against both receipts.
// Older receivers may omit the digest, in which case their length still applies.
func readUpload(ctx context.Context, got transfer.Receipt, deviceValues map[string]string) (string, error) {
	if got.Bytes < 0 {
		return "", failure.New(failure.CodeUnconfirmed, "connector: backup").Because("size_mismatch")
	}
	if v, ok := deviceValues["bytes"]; ok {
		if n, err := strconv.ParseInt(v, 10, 64); err != nil || n != got.Bytes {
			return "", failure.New(failure.CodeUnconfirmed, "connector: backup").Because("size_mismatch")
		}
	}
	// ReadFile probes one byte beyond the limit to detect a growing spool file.
	data, sum, err := disk.ReadFile(ctx, got.Path, min(got.Bytes, math.MaxInt64-1))
	if errors.Is(err, disk.ErrUnsafe) || err == nil && int64(len(data)) != got.Bytes {
		return "", failure.New(failure.CodeUnconfirmed, "connector: backup").Because("size_mismatch")
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return "", extension.Failure("connector: backup", err, "")
	}
	if err != nil {
		return "", failure.Wrap(failure.CodeStorage, "connector: backup", err)
	}
	if got.SHA256 != "" && !strings.EqualFold(got.SHA256, sum) {
		return "", failure.New(failure.CodeUnconfirmed, "connector: backup").Because("digest_mismatch")
	}
	if len(data) == 0 {
		return "", failure.New(failure.CodeIncomplete, "connector: backup").Because("config_truncated")
	}
	return text(data), nil
}

// Freeze the name once, before the device sees it. The receiver may have
// advanced to another file by the time we retrieve the receipt.
func (s *Session) reserveUpload(peer netip.Addr) (transfer.Reservation, string, error) {
	info, _ := driver.ExportDetails(s.drv)
	// Exporters without protocol metadata still validate the request themselves.
	if len(info.Protocols) > 0 && !slices.Contains(info.Protocols, string(driver.ProtocolTFTP)) {
		return nil, "", failure.New(failure.CodeUnsupported, "connector: backup")
	}
	res, err := s.reserveName(peer, info.FixedFile)
	if err != nil {
		return nil, "", err
	}
	if extension.Nil(res) {
		return nil, "", failure.New(failure.CodeInvalid, "connector: backup").Because("reservation_mismatch")
	}
	file := res.File()
	if file == "" || info.FixedFile != "" && file != info.FixedFile {
		return nil, "", rejectReservation(res)
	}
	return res, file, nil
}

func (s *Session) reserveName(peer netip.Addr, fixed string) (transfer.Reservation, error) {
	if fixed != "" {
		if !peer.IsValid() || peer.IsUnspecified() || peer.IsMulticast() {
			return nil, failure.New(failure.CodeInvalid, "connector: backup").Because("fixed_peer_required")
		}
		receiver, ok := s.rcv.(transfer.FixedReceiver)
		if !ok {
			return nil, failure.New(failure.CodeUnsupported, "connector: backup").Because("fixed_filename")
		}
		return receiver.ReserveFile(fixed, peer)
	}
	label := s.dev.Name
	if label == "" {
		label = s.t.Host()
	}
	if label == "" {
		label = s.dev.ID
	}
	return s.rcv.Reserve(label, peer)
}

func rejectReservation(r transfer.Reservation) error {
	r.Cancel()
	mismatch := failure.New(failure.CodeInvalid, "connector: backup").Because("reservation_mismatch")
	if pending, ok := r.(transfer.RecoverableReservation); ok {
		if err := pending.Release(); err != nil {
			return errors.Join(mismatch, failure.Wrap(failure.CodeStorage, "connector: release", err))
		}
	}
	return mismatch
}

// text returns data as a configuration, or "" when it is not text.
func text(data []byte) string {
	if utf8.Valid(data) && !bytes.ContainsRune(data, 0) {
		return string(data)
	}
	return ""
}
