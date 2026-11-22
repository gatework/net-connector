package ssh

import (
	"context"
	"errors"
	"io"
	"os"

	"github.com/pkg/sftp"

	"github.com/gatework/net-connector/transport"
	"github.com/gatework/netops/failure"
)

var _ transport.Fetcher = (*Dialer)(nil)

// Fetch copies path from the device's SFTP subsystem into w, or through
// "scp -f" when the device has no SFTP subsystem. It opens its
// own SSH connection, with the same host key policy and jump host as
// Dial, and closes it when done or when ctx ends.
func (d *Dialer) Fetch(ctx context.Context, t transport.Target, a transport.Auth, path string, w io.Writer, limit int64) (int64, error) {
	if path == "" || limit <= 0 {
		return 0, failure.New(failure.CodeInvalid, "ssh: fetch")
	}
	c, closers, err := d.connect(ctx, t, a)
	if err != nil {
		return 0, err
	}
	defer closeAll(closers)
	stop := context.AfterFunc(ctx, func() { closeAll(closers) })
	defer stop()
	sc, err := sftp.NewClient(c)
	if err != nil {
		// No SFTP subsystem: many devices only run an SCP server.
		n, serr := scpFetch(c, path, w, limit)
		if failure.Reason(serr) == "no_scp" {
			return 0, failure.Wrap(failure.CodeUnsupported, "ssh: fetch", errors.Join(err, serr)).Because("no_file_transfer")
		}
		return n, serr
	}
	defer sc.Close()
	f, err := sc.Open(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return 0, failure.Wrap(failure.CodeRejected, "ssh: fetch", err).Because("file_missing")
		}
		return 0, failure.Wrap(failure.CodeRejected, "ssh: fetch", err)
	}
	defer f.Close()
	n, err := io.Copy(w, io.LimitReader(f, limit+1))
	switch {
	case ctx.Err() != nil:
		return n, transport.Classify("ssh: fetch", ctx.Err())
	case err != nil:
		return n, failure.Wrap(failure.CodeIncomplete, "ssh: fetch", err).Because("transfer_failed")
	case n > limit:
		return n, failure.New(failure.CodeLimit, "ssh: fetch").Because("file_too_large")
	}
	return n, nil
}
