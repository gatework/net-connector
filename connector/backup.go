package connector

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"math"
	"net/netip"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/gatework/net-connector/driver"
	"github.com/gatework/net-connector/terminal"
	"github.com/gatework/net-connector/transfer"
	"github.com/gatework/netops/failure"
	"github.com/gatework/netops/store/disk"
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
	// Save saves the running configuration before a ViaTFTP or ViaSFTP
	// transfer. It requires a writable session.
	Save bool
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
	// Received records the transfer evidence for TFTP and SFTP.
	Received *transfer.Receipt `json:"received,omitempty"`
}

// Backup reads the configuration, over the session or through a device
// upload whose arrival the receiver confirms. A TFTP backup succeeds only
// when the server received the reserved file from the device and, when
// the device reported a byte count, the counts agree. An empty upload
// or download cannot confirm a configuration backup.
func (s *Session) Backup(ctx context.Context, o BackupOptions) (result Backup, err error) {
	save := o.Save && (o.Via == ViaTFTP || o.Via == ViaSFTP)
	ctx, done, err := s.acquireOp(ctx, &operation{kind: OpBackup, via: o.Via, save: save}, false)
	if err != nil {
		return Backup{}, err
	}
	defer func() { done(err) }()

	var b Backup
	err = s.op(ctx, OpBackup, nil, save, func(ctx context.Context) error {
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
	default:
		return Backup{}, failure.New(failure.CodeInvalid, "connector: backup").Because("via")
	}
	if s.rcv == nil {
		return Backup{}, failure.New(failure.CodeInvalid, "connector: backup").Because("no_receiver")
	}
	if _, ok := driver.As[driver.Exporter](s.drv); !ok {
		return Backup{}, failure.New(failure.CodeUnsupported, "connector: backup")
	}
	peer := s.dev.Mgmt.Unmap()
	if o.AnySource {
		peer = netip.Addr{}
	}
	res, err := s.reserveUpload(peer)
	if err != nil {
		return Backup{}, err
	}
	if res == nil {
		return Backup{}, failure.New(failure.CodeInvalid, "connector: backup").Because("reservation_mismatch")
	}
	defer res.Cancel()
	s.emit(ctx, Event{Kind: TransferReserved})
	p, err := s.exportProcedure(driver.Export{Server: s.rcv.Address(), File: res.File(), VRF: o.VRF})
	if err != nil {
		return Backup{}, err
	}
	if o.Save {
		if err := s.planProcedure(ctx, OpExport, p, false); err != nil {
			return Backup{}, err
		}
		if err := s.save(ctx); err != nil {
			return Backup{}, err
		}
	}
	rec, err := s.runExport(ctx, p, res.File())
	b := Backup{Via: ViaTFTP, Device: &rec}
	if err != nil {
		return b, err
	}
	wait := o.Timeout
	if wait <= 0 {
		wait = time.Minute
	}
	wctx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	s.emit(wctx, Event{Kind: TransferWaiting})
	got, err := res.Wait(wctx)
	if err != nil {
		return b, failure.Wrap(failure.CodeUnconfirmed, "connector: backup", err).Because("not_received")
	}
	b.Received = &got
	if got.File != res.File() || peer.IsValid() && got.Peer.Unmap() != peer {
		return b, failure.New(failure.CodeUnconfirmed, "connector: backup").Because("receipt_mismatch")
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

func (s *Session) reserveUpload(peer netip.Addr) (transfer.Reservation, error) {
	info, _ := driver.ExportDetails(s.drv)
	if info.FixedFile != "" {
		if !peer.IsValid() || peer.IsUnspecified() || peer.IsMulticast() {
			return nil, failure.New(failure.CodeInvalid, "connector: backup").Because("fixed_peer_required")
		}
		receiver, ok := s.rcv.(transfer.FixedReceiver)
		if !ok {
			return nil, failure.New(failure.CodeUnsupported, "connector: backup").Because("fixed_filename")
		}
		r, err := receiver.ReserveFile(info.FixedFile, peer)
		if err != nil {
			return nil, err
		}
		if r == nil || r.File() != info.FixedFile {
			if r != nil {
				r.Cancel()
			}
			return nil, failure.New(failure.CodeInvalid, "connector: backup").Because("reservation_mismatch")
		}
		return r, nil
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

// text returns data as a configuration, or "" when it is not text.
func text(data []byte) string {
	if utf8.Valid(data) && !bytes.ContainsRune(data, 0) {
		return string(data)
	}
	return ""
}

// pull fetches o.Path over SFTP. The receipt's Path is empty: the file is
// returned in memory, bounded by Options.MaxOutput.
func (s *Session) pull(ctx context.Context, o BackupOptions) (Backup, error) {
	if s.fetch == nil {
		return Backup{}, failure.New(failure.CodeUnsupported, "connector: backup").Because("no_sftp_transport")
	}
	if !terminal.SafeWord(o.Path) {
		return Backup{}, failure.New(failure.CodeInvalid, "connector: backup").Because("path")
	}
	if o.Save {
		if err := s.save(ctx); err != nil {
			return Backup{}, err
		}
	}
	wait := o.Timeout
	if wait <= 0 {
		wait = time.Minute
	}
	ctx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	if err := s.allowed(ctx, false); err != nil {
		return Backup{}, err
	}
	data, err := s.fetch(s.trace(ctx), o.Path)
	if err != nil {
		return Backup{Via: ViaSFTP}, err
	}
	sum := sha256.Sum256(data)
	rec := transfer.Receipt{
		File: o.Path, Bytes: int64(len(data)), SHA256: hex.EncodeToString(sum[:]),
		Peer: s.dev.Mgmt, At: s.now().UTC(),
	}
	b := Backup{Via: ViaSFTP, Text: text(data), Received: &rec}
	if b.Text == "" {
		b.Binary = data
	}
	return b, nil
}

// download enforces the session's memory bound even for a custom Fetcher.
// A failed write must not turn into a successful partial receipt.
type download struct {
	buf   bytes.Buffer
	limit int64
	err   error
}

func (d *download) Write(p []byte) (int, error) {
	if d.err != nil {
		return 0, d.err
	}
	if int64(len(p)) > d.limit-int64(d.buf.Len()) {
		d.err = failure.New(failure.CodeLimit, "connector: backup").Because("file_too_large")
		return 0, d.err
	}
	return d.buf.Write(p)
}

func (d *download) verify(n int64, err error) ([]byte, error) {
	switch {
	case d.err != nil:
		return nil, d.err
	case err != nil:
		return nil, err
	case n != int64(d.buf.Len()):
		return nil, failure.New(failure.CodeUnconfirmed, "connector: backup").Because("size_mismatch")
	case n == 0:
		return nil, failure.New(failure.CodeIncomplete, "connector: backup").Because("config_truncated")
	}
	return d.buf.Bytes(), nil
}
