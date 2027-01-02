package ssh

import (
	"context"
	"errors"
	"io"
	"os"
	"sync"

	"github.com/pkg/sftp"

	"github.com/gatework/net-connector/internal/extension"
	"github.com/gatework/net-connector/transport"
	"github.com/gatework/netops/v2/failure"
)

var _ transport.Fetcher = (*Dialer)(nil)

// Fetch copies path from the device's SFTP subsystem into w, or through
// "scp -f" when the device has no SFTP subsystem. It opens its
// own SSH connection, with the same host key policy and jump host as
// Dial, and closes it when done or when ctx ends.
func (d *Dialer) Fetch(ctx context.Context, t transport.Target, a transport.Auth, path string, w io.Writer, limit int64) (int64, error) {
	if path == "" || limit <= 0 || extension.Nil(w) {
		return 0, failure.New(failure.CodeInvalid, "ssh: fetch")
	}
	c, root, err := d.Connect(ctx, t, a)
	if err != nil {
		return 0, err
	}
	closeRoot := sync.OnceFunc(func() { _ = root.Close() })
	defer closeRoot()
	stop := context.AfterFunc(ctx, closeRoot)
	defer stop()
	var n int64
	sc, openErr := sftp.NewClient(c)
	if openErr == nil {
		n, err = sftpFetch(sc, path, w, limit)
		// Close joins the SFTP reader and may itself need cancellation
		// to unblock it. Check the context after the reader has exited.
		_ = sc.Close()
	} else if ctx.Err() == nil {
		// No SFTP subsystem: many devices only run an SCP server.
		n, err = scpFetch(c, path, w, limit)
		if failure.Reason(err) == "no_scp" {
			err = failure.Wrap(failure.CodeUnsupported, "ssh: fetch", errors.Join(openErr, err)).Because("no_file_transfer")
		}
	}
	// Closing the underlying connection unblocks every phase of either
	// protocol. Report the cancellation that caused the I/O error.
	if ctx.Err() != nil {
		return n, transport.Classify("ssh: fetch", ctx.Err())
	}
	return n, err
}

func sftpFetch(sc *sftp.Client, path string, w io.Writer, limit int64) (n int64, err error) {
	f, err := sc.Open(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return 0, failure.Wrap(failure.CodeRejected, "ssh: fetch", err).Because("file_missing")
		}
		return 0, failure.Wrap(failure.CodeRejected, "ssh: fetch", err)
	}
	// CLOSE is a remote request. Preserve bytes already copied, but do
	// not certify the transfer if the server rejects its final status.
	defer func() {
		if closeErr := f.Close(); closeErr != nil && err == nil {
			err = failure.Wrap(failure.CodeIncomplete, "ssh: fetch", closeErr).Because("transfer_failed")
		}
	}()
	n, err = io.Copy(w, io.LimitReader(f, limit))
	if err == nil && n == limit {
		// Probe for overflow without adding to limit or writing past it.
		var extra [1]byte
		_, err = io.ReadFull(f, extra[:])
		if err == nil {
			return n, failure.New(failure.CodeLimit, "ssh: fetch").Because("file_too_large")
		}
		if errors.Is(err, io.EOF) {
			return n, nil
		}
	}
	if err != nil {
		return n, failure.Wrap(failure.CodeIncomplete, "ssh: fetch", err).Because("transfer_failed")
	}
	return n, nil
}
