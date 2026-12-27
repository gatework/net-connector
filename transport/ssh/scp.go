package ssh

import (
	"bufio"
	"errors"
	"io"
	"regexp"
	"strconv"
	"strings"

	xssh "golang.org/x/crypto/ssh"

	"github.com/gatework/netops/v2/failure"
)

// scpPath is what a path may contain: it is placed on a remote command
// line.
var scpPath = regexp.MustCompile(`^[A-Za-z0-9._:/@-]+$`)

// scpFetch copies one file with the SCP source protocol ("scp -f"):
//
//	client: \0          server: C<mode> <size> <name>\n
//	client: \0          server: <size bytes> \0
//	client: \0
//
// A server status byte 1 or 2 carries an error message.
func scpFetch(c *xssh.Client, path string, w io.Writer, limit int64) (int64, error) {
	if !scpPath.MatchString(path) {
		return 0, failure.New(failure.CodeInvalid, "ssh: scp").Because("path")
	}
	sess, err := c.NewSession()
	if err != nil {
		return 0, failure.Wrap(failure.CodeClosed, "ssh: scp", err)
	}
	defer sess.Close()
	in, err := sess.StdinPipe()
	if err != nil {
		return 0, failure.Wrap(failure.CodeInternal, "ssh: scp", err)
	}
	out, err := sess.StdoutPipe()
	if err != nil {
		return 0, failure.Wrap(failure.CodeInternal, "ssh: scp", err)
	}
	if err := sess.Start("scp -f " + path); err != nil {
		return 0, failure.Wrap(failure.CodeUnsupported, "ssh: scp", err).Because("no_scp")
	}
	defer in.Close()
	return scpReceive(out, in, w, limit)
}

func scpReceive(out io.Reader, in, w io.Writer, limit int64) (int64, error) {
	r := bufio.NewReaderSize(out, scpControlLimit)
	ack := func() error {
		n, err := in.Write([]byte{0})
		if err == nil && n != 1 {
			return io.ErrShortWrite
		}
		return err
	}
	if err := ack(); err != nil {
		return 0, failure.Wrap(failure.CodeUnsupported, "ssh: scp", err).Because("no_scp")
	}
	size, err := scpHeader(r)
	if err != nil {
		return 0, err
	}
	if size > limit {
		return 0, failure.New(failure.CodeLimit, "ssh: scp").Because("file_too_large")
	}
	if err := ack(); err != nil {
		return 0, failure.Wrap(failure.CodeIncomplete, "ssh: scp", err).Because("transfer_failed")
	}
	// CopyN discards a final write error when the byte count equals size.
	n, err := io.Copy(w, io.LimitReader(r, size))
	if err == nil && n != size {
		err = io.ErrUnexpectedEOF
	}
	if err != nil {
		return n, failure.Wrap(failure.CodeIncomplete, "ssh: scp", err).Because("transfer_failed")
	}
	if err := scpStatus(r); err != nil {
		return n, err
	}
	if err := ack(); err != nil {
		return n, failure.Wrap(failure.CodeIncomplete, "ssh: scp", err).Because("transfer_failed")
	}
	return n, nil
}

// Control records are independent of the payload limit. Do not accumulate
// fragments while waiting for an unterminated header or refusal.
const scpControlLimit = 4 << 10

func scpLine(r *bufio.Reader) (string, error) {
	line, err := r.ReadSlice('\n')
	if errors.Is(err, bufio.ErrBufferFull) || len(line) > scpControlLimit {
		return "", failure.New(failure.CodeLimit, "ssh: scp").Because("control_line_too_long")
	}
	if err != nil {
		return "", failure.Wrap(failure.CodeIncomplete, "ssh: scp", err).Because("transfer_failed")
	}
	return string(line), nil
}

// scpHeader reads the file header and returns the size. A first read that
// ends the stream means the device has no SCP server.
func scpHeader(r *bufio.Reader) (int64, error) {
	b, err := r.ReadByte()
	if err != nil {
		return 0, failure.Wrap(failure.CodeUnsupported, "ssh: scp", err).Because("no_scp")
	}
	line, err := scpLine(r)
	if err != nil {
		return 0, err
	}
	switch b {
	case 'C':
	case 1, 2:
		return 0, scpRefusal(line)
	default:
		return 0, failure.New(failure.CodeProtocol, "ssh: scp").Because("bad_header")
	}
	// "0644 <size> <name>"
	f := strings.Fields(line)
	if len(f) < 3 {
		return 0, failure.New(failure.CodeProtocol, "ssh: scp").Because("bad_header")
	}
	size, err := strconv.ParseInt(f[1], 10, 64)
	if err != nil || size < 0 {
		return 0, failure.New(failure.CodeProtocol, "ssh: scp").Because("bad_header")
	}
	return size, nil
}

func scpStatus(r *bufio.Reader) error {
	b, err := r.ReadByte()
	if err != nil {
		return failure.Wrap(failure.CodeIncomplete, "ssh: scp", err).Because("transfer_failed")
	}
	if b == 0 {
		return nil
	}
	if b != 1 && b != 2 {
		return failure.New(failure.CodeProtocol, "ssh: scp").Because("bad_status")
	}
	line, err := scpLine(r)
	if err != nil {
		return err
	}
	return scpRefusal(line)
}

// scpRefusal classifies a server error message. The message is device
// output, so the error carries only the reason.
func scpRefusal(msg string) error {
	if strings.Contains(strings.ToLower(msg), "no such file") {
		return failure.New(failure.CodeRejected, "ssh: scp").Because("file_missing")
	}
	return failure.New(failure.CodeRejected, "ssh: scp").Because("refused")
}
