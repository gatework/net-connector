package connector

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"

	"github.com/gatework/net-connector/internal/extension"
	"github.com/gatework/net-connector/terminal"
	"github.com/gatework/net-connector/transfer"
	"github.com/gatework/netops/v2/budget"
	"github.com/gatework/netops/v2/failure"
)

// pull fetches o.Path over SFTP. The receipt's Path is empty: the file is
// returned in memory, bounded by Options.MaxOutput.
func (s *Session) pull(ctx context.Context, o BackupOptions) (Backup, error) {
	b := Backup{Via: ViaSFTP}
	if s.fetch == nil {
		return b, failure.New(failure.CodeUnsupported, "connector: backup").Because("no_sftp_transport")
	}
	if !terminal.SafeWord(o.Path) {
		return b, failure.New(failure.CodeInvalid, "connector: backup").Because("path")
	}
	budget := budget.FromContext(ctx)
	limit := s.maxOutput
	if budget != nil {
		var release func()
		var err error
		limit, release, err = budget.TryAcquire(ctx, s.dev.Mgmt, limit)
		if err != nil {
			return b, err
		}
		defer release()
	}
	// Fetch opens another connection while the CLI is still active. Never
	// wait on ourselves for a second slot.
	release, err := s.limits.reserve(ctx, s.dev.Mgmt, false)
	if err != nil {
		return b, err
	}
	defer release()
	ctx, cancel := s.transferContext(ctx, o)
	defer cancel()
	if err := s.allowed(ctx, false); err != nil {
		return b, err
	}
	data, err := s.fetch(s.trace(ctx), o.Path, limit)
	if err != nil {
		return b, err
	}
	if err := ctx.Err(); err != nil {
		return b, extension.Failure("connector: backup", err, "")
	}
	if budget != nil {
		if err := budget.Charge(ctx, s.dev.Mgmt, int64(len(data))); err != nil {
			return b, err
		}
	}
	sum := sha256.Sum256(data)
	rec := transfer.Receipt{
		File: o.Path, Bytes: int64(len(data)), SHA256: hex.EncodeToString(sum[:]),
		Peer: s.dev.Mgmt, At: s.now().UTC(),
	}
	b.Text, b.Received = text(data), &rec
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
		return nil, extension.Failure("connector: fetch", err, fetchReason(err))
	case n != int64(d.buf.Len()):
		return nil, failure.New(failure.CodeUnconfirmed, "connector: backup").Because("size_mismatch")
	case n == 0:
		return nil, failure.New(failure.CodeIncomplete, "connector: backup").Because("config_truncated")
	}
	return d.buf.Bytes(), nil
}

func fetchReason(err error) string {
	switch reason := failure.Reason(err); reason {
	case "file_missing", "file_too_large", "no_scp", "no_file_transfer", "transfer_failed", "control_line_too_long",
		"bad_header", "bad_status", "refused", "path":
		return reason
	default:
		return extension.DialReason(err)
	}
}
