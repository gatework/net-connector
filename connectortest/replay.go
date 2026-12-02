package connectortest

import (
	"io"
	"os"
	"strings"
	"testing"

	"github.com/gatework/expect"
	"github.com/gatework/expect/record"
)

// Replay plays a cast transcript recorded by expect (terminal.Options.
// Recorder) as the device, so a session captured on real equipment
// becomes an offline regression test: the device's output is sent again
// and what the code under test sends is checked against what was sent
// then. Redacted secrets match any text (Step.Masked).
func Replay(tb testing.TB, castPath string) (io.ReadWriteCloser, *Device) {
	tb.Helper()
	f, err := os.Open(castPath)
	if err != nil {
		tb.Fatal(err)
	}
	defer f.Close()
	c, err := record.ReadCast(f)
	if err != nil {
		tb.Fatal(err)
	}
	return Start(tb, CastSteps(c)...)
}

// CastSteps converts a cast into a script: each run of input frames is
// what the next step wants, and the output frames after it what it sends.
func CastSteps(c *record.Cast) []Step {
	var steps []Step
	var want, send strings.Builder
	flush := func() {
		if want.Len() == 0 && send.Len() == 0 {
			return
		}
		w := want.String()
		steps = append(steps, Step{Want: w, Masked: strings.Contains(w, expect.Mask), Send: send.String()})
		want.Reset()
		send.Reset()
	}
	for _, fr := range c.Frames {
		switch fr.Kind {
		case record.FrameInput:
			if send.Len() > 0 {
				flush()
			}
			want.WriteString(fr.Data)
		case record.FrameOutput:
			send.WriteString(fr.Data)
		case record.FrameResize, record.FrameMarker:
		}
	}
	flush()
	return steps
}
