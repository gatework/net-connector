package connector

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net/netip"
	"os"
	"strconv"
	"time"
	"unicode/utf8"

	"github.com/gatework/net-connector/driver"
	"github.com/gatework/net-connector/terminal"
	"github.com/gatework/net-connector/transfer"
	"github.com/gatework/netops/failure"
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
	// Save saves the running configuration first (ViaTFTP), on platforms
	// that upload the startup file. It is a change: HA standbys refuse.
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
// the device reported a byte count, the counts agree.
func (s *Session) Backup(ctx context.Context, o BackupOptions) (Backup, error) {
	var b Backup
	err := s.perform(ctx, OpBackup, nil, false, func(ctx context.Context) (*terminal.Receipt, error) {
		var err error
		b, err = s.backup(ctx, o)
		return b.Device, err
	})
	return b, err
}

func (s *Session) backup(ctx context.Context, o BackupOptions) (Backup, error) {
	switch o.Via {
	case ViaSession:
		text, err := s.Config(ctx)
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
	if o.Save {
		if err := s.Save(ctx); err != nil {
			return Backup{}, err
		}
	}
	peer := s.dev.Mgmt
	if o.AnySource {
		peer = netip.Addr{}
	}
	label := s.dev.Name
	if label == "" {
		label = s.t.Host()
	}
	if label == "" {
		label = s.dev.ID
	}
	res, err := s.rcv.Reserve(label, peer)
	if err != nil {
		return Backup{}, err
	}
	defer res.Cancel()
	rec, err := s.Export(ctx, driver.Export{Server: s.rcv.Address(), File: res.File(), VRF: o.VRF})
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
	got, err := res.Wait(wctx)
	if err != nil {
		return b, failure.Wrap(failure.CodeUnconfirmed, "connector: backup", err).Because("not_received")
	}
	b.Received = &got
	if v, ok := rec.Values["bytes"]; ok {
		if n, perr := strconv.ParseInt(v, 10, 64); perr == nil && n != got.Bytes {
			return b, failure.New(failure.CodeUnconfirmed, "connector: backup").Because("size_mismatch")
		}
	}
	data, err := os.ReadFile(got.Path)
	if err != nil {
		return b, failure.Wrap(failure.CodeStorage, "connector: backup", err)
	}
	b.Text = text(data)
	return b, nil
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
		if err := s.Save(ctx); err != nil {
			return Backup{}, err
		}
	}
	wait := o.Timeout
	if wait <= 0 {
		wait = time.Minute
	}
	ctx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	var buf bytes.Buffer
	h := sha256.New()
	n, err := s.fetch(ctx, o.Path, io.MultiWriter(&buf, h))
	if err != nil {
		return Backup{Via: ViaSFTP}, err
	}
	rec := transfer.Receipt{File: o.Path, Bytes: n, SHA256: hex.EncodeToString(h.Sum(nil)), Peer: s.dev.Mgmt, At: s.now().UTC()}
	b := Backup{Via: ViaSFTP, Text: text(buf.Bytes()), Received: &rec}
	if b.Text == "" && buf.Len() > 0 {
		b.Binary = buf.Bytes()
	}
	return b, nil
}
