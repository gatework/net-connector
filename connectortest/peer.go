package connectortest

import (
	"bytes"
	"fmt"
	"io"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gatework/expect"
)

// Step is one turn of a scripted device. When Want is set the device first
// reads exactly those bytes; then it waits Wait and sends Send. Close ends
// the stream after Send.
type Step struct {
	Want string
	// Masked makes each expect.Mask in Want match whatever the code under
	// test sends up to the text after it (a line ending when it ends
	// Want), for transcripts whose secrets were redacted.
	Masked bool
	Wait   time.Duration
	Send   string
	Close  bool
}

// Send returns a step that only sends.
func Send(s string) Step { return Step{Send: s} }

// Reply returns a step that reads want and answers send.
func Reply(want, send string) Step { return Step{Want: want, Send: send} }

// Later returns a step that waits d, then sends s: output that arrives
// late, such as an asynchronous message after a prompt.
func Later(d time.Duration, s string) Step { return Step{Wait: d, Send: s} }

// Hangup returns a step that reads want and closes the stream.
func Hangup(want string) Step { return Step{Want: want, Close: true} }

// Device is a running fake device.
type Device struct {
	tb     testing.TB
	conn   net.Conn
	done   chan struct{}
	mu     sync.Mutex
	err    error
	steps  int
	total  int
	stream *bytes.Buffer
}

// Start runs script on one end of an in-memory pipe and returns the other
// end for the code under test. At cleanup it fails tb unless the whole
// script ran and every byte matched.
func Start(tb testing.TB, script ...Step) (io.ReadWriteCloser, *Device) {
	tb.Helper()
	client, server := net.Pipe()
	d := &Device{tb: tb, conn: server, done: make(chan struct{}), total: len(script), stream: &bytes.Buffer{}}
	go d.serve(script)
	tb.Cleanup(func() {
		_ = client.Close()
		select {
		case <-d.done:
		case <-time.After(5 * time.Second):
			tb.Error("connectortest: device did not stop")
		}
		if err := d.Err(); err != nil {
			tb.Error(err)
		}
	})
	return client, d
}

// Err returns the first mismatch, or an error when the script did not run
// to the end.
func (d *Device) Err() error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.err != nil {
		return d.err
	}
	if d.steps < d.total {
		return fmt.Errorf("connectortest: script stopped at step %d of %d", d.steps+1, d.total)
	}
	return nil
}

// Received exposes the original input bytes for explicit assertions.
// They may contain fixture passwords and must not be logged.
func (d *Device) Received() string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.stream.String()
}

func (d *Device) fail(format string, args ...any) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.err == nil {
		d.err = fmt.Errorf(format, args...)
	}
}

// want reads the bytes st expects, letting masks absorb secrets.
func (d *Device) want(st Step) error {
	parts := []string{st.Want}
	if st.Masked {
		parts = strings.Split(st.Want, expect.Mask)
	}
	var got []byte
	b := make([]byte, 1)
	read := func() error {
		if _, err := d.conn.Read(b); err != nil {
			return fmt.Errorf("unexpected end after %d input bytes: %w", len(got), err)
		}
		got = append(got, b[0])
		d.mu.Lock()
		d.stream.WriteByte(b[0])
		d.mu.Unlock()
		return nil
	}
	for i, part := range parts {
		if i > 0 { // a mask: read until part follows it
			end := part
			if end == "" {
				end = "\n"
			}
			for !bytes.HasSuffix(got, []byte(end)) {
				if err := read(); err != nil {
					return err
				}
			}
			continue
		}
		for start := len(got); len(got)-start < len(part); {
			if err := read(); err != nil {
				return err
			}
			if !strings.HasPrefix(part, string(got[start:])) {
				return fmt.Errorf("unexpected input at byte %d", len(got))
			}
		}
	}
	return nil
}

func (d *Device) serve(script []Step) {
	defer close(d.done)
	defer func() { _ = d.conn.Close() }()
	for i, st := range script {
		if st.Want != "" {
			if err := d.want(st); err != nil {
				d.fail("connectortest: step %d: %v", i+1, err)
				return
			}
		}
		if st.Wait > 0 {
			time.Sleep(st.Wait)
		}
		if st.Send != "" {
			if _, err := io.WriteString(d.conn, st.Send); err != nil {
				d.fail("connectortest: step %d: send: %v", i+1, err)
				return
			}
		}
		d.mu.Lock()
		d.steps = i + 1
		d.mu.Unlock()
		if st.Close {
			return
		}
	}
	// Anything the client sends after the script is unexpected.
	var extra [1]byte
	if n, _ := d.conn.Read(extra[:]); n > 0 {
		d.fail("connectortest: unexpected input after step %d", len(script))
	}
}
