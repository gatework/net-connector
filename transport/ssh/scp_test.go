package ssh

import (
	"bufio"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/gatework/netops/v2/failure"
)

func TestSCPBoundsControlLines(t *testing.T) {
	t.Parallel()
	const marker = "untrusted"
	long := strings.Repeat(marker, 1<<13)
	for _, tc := range []struct {
		name, line string
		status     bool
	}{
		{"file", "C0644 12 " + long + "\n", false},
		{"refusal", "\x01" + long + "\n", false},
		{"trailer", "\x02" + long, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			src := strings.NewReader(tc.line)
			r := bufio.NewReader(src)
			var err error
			if tc.status {
				err = scpStatus(r)
			} else {
				_, err = scpHeader(r)
			}
			if failure.Primary(err) != failure.CodeLimit || src.Len() == 0 || strings.Contains(err.Error(), marker) {
				t.Fatalf("control line read with remaining=%d, error=%v", src.Len(), err)
			}
		})
	}
}

type failingACK struct {
	writes int
	err    error
}

func (w *failingACK) Write(p []byte) (int, error) {
	w.writes++
	if w.writes == 3 {
		return 0, w.err
	}
	return len(p), nil
}

func TestSCPRequiresFinalACK(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name        string
		fault, want error
	}{
		{"stopped", io.ErrClosedPipe, io.ErrClosedPipe},
		{"short", nil, io.ErrShortWrite},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ack := &failingACK{err: tc.fault}
			n, err := scpReceive(strings.NewReader("C0644 3 startup.cfg\nabc\x00"), ack, io.Discard, 3)
			if n != 3 || ack.writes != 3 || failure.Primary(err) != failure.CodeIncomplete || !errors.Is(err, tc.want) {
				t.Fatalf("%d ACKs, %d bytes, final ACK failure lost: %v", ack.writes, n, err)
			}
		})
	}
}
