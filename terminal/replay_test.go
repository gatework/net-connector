package terminal_test

import (
	"errors"
	"io"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/text/encoding"

	"github.com/gatework/expect"
	"github.com/gatework/net-connector/connectortest"
	"github.com/gatework/net-connector/terminal"
	"github.com/gatework/netops/v2/failure"
)

// memoryRecording turns redacted chunks into a script for a second session.
type memoryRecording struct {
	label    string
	steps    []connectortest.Step
	closes   int
	closeErr error
}

func (r *memoryRecording) Received(p []byte) error {
	if r.closes > 0 {
		return io.ErrClosedPipe
	}
	if len(r.steps) == 0 {
		r.steps = append(r.steps, connectortest.Step{})
	}
	r.steps[len(r.steps)-1].Send += string(p)
	return nil
}

func (r *memoryRecording) Sent(p []byte) error {
	if r.closes > 0 {
		return io.ErrClosedPipe
	}
	if len(r.steps) == 0 || r.steps[len(r.steps)-1].Send != "" {
		r.steps = append(r.steps, connectortest.Step{})
	}
	step := &r.steps[len(r.steps)-1]
	step.Want += string(p)
	step.Masked = strings.Contains(step.Want, expect.Mask)
	return nil
}

func (r *memoryRecording) Close() error {
	r.closes++
	return r.closeErr
}

func (r *memoryRecording) open(label string) (terminal.Recording, error) {
	r.label = label
	return r, nil
}

func (r *memoryRecording) text() string {
	var b strings.Builder
	for _, step := range r.steps {
		b.WriteString(step.Want)
		b.WriteString(step.Send)
	}
	return b.String()
}

// workflow is the code under test: log in, escalate, read a paged command.
func workflow(t *testing.T, s *terminal.Session) []string {
	t.Helper()
	if err := s.Login(t.Context()); err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, cmd := range []string{"show version", "show clock"} {
		r, err := s.Run(t.Context(), terminal.Command{Text: cmd})
		if err != nil {
			t.Fatalf("%s: %v", cmd, err)
		}
		out = append(out, r.Text())
	}
	return out
}

// TestReplayRegression repeats the workflow against the redacted stream.
func TestReplayRegression(t *testing.T) {
	t.Parallel()
	var rec memoryRecording
	stream, _ := connectortest.Start(t, steps(
		connectortest.Reply("show version\n", "show version\r\nCisco IOS Software\r\n --More-- "),
		connectortest.Reply(" ", "\b\b\b\b\b\b\b\b\b\b          \b\b\b\b\b\b\b\b\b\bUptime is 3 weeks\r\nsw1#"),
		connectortest.Reply("show clock\n", "show clock\r\n10:00:00 UTC\r\nsw1#"),
	)...)
	s, err := terminal.New(stream, grammar(), creds(), terminal.Options{Timeout: 2 * time.Second, Recorder: rec.open})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	want := workflow(t, s)
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if log := rec.text(); strings.Contains(log, "s3cret") || strings.Contains(log, "en4ble") {
		t.Fatal("the transcript holds a credential")
	}

	replayed, _ := connectortest.Start(t, rec.steps...)
	rs, err := terminal.New(replayed, grammar(), creds(), terminal.Options{Timeout: 2 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	defer rs.Close()
	got := workflow(t, rs)
	if strings.Join(got, "|") != strings.Join(want, "|") || want[0] != "Cisco IOS Software\nUptime is 3 weeks" {
		t.Fatalf("replayed %q, recorded %q", got, want)
	}
}

func TestRecordingSetupFailures(t *testing.T) {
	t.Parallel()
	private := errors.New("private recorder failure")
	for _, tc := range []struct {
		name     string
		recorder terminal.Recorder
		want     error
	}{
		{"open error", func(string) (terminal.Recording, error) { return nil, private }, private},
		{"nil", func(string) (terminal.Recording, error) { return nil, nil }, nil},
		{"typed nil", func(string) (terminal.Recording, error) { return (*memoryRecording)(nil), nil }, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			local, peer := net.Pipe()
			defer local.Close()
			defer peer.Close()
			s, err := terminal.New(local, grammar(), creds(), terminal.Options{Recorder: tc.recorder})
			if s != nil || code(err) != failure.CodeInternal || strings.Contains(err.Error(), "private") ||
				tc.want != nil && !errors.Is(err, tc.want) {
				t.Fatalf("session %v, setup failure %v", s != nil, err)
			}
			if err := local.SetDeadline(time.Time{}); err != nil {
				t.Fatalf("setup failure took ownership of the transport: %v", err)
			}
		})
	}
}

func TestRecordingClosesAfterSessionSetupFailure(t *testing.T) {
	t.Parallel()
	local, peer := net.Pipe()
	defer local.Close()
	defer peer.Close()
	rec := memoryRecording{closeErr: errors.New("private close error")}
	// A typed nil reaches the engine's charset validation after open.
	var bad *struct{ encoding.Encoding }
	s, err := terminal.New(local, grammar(), creds(), terminal.Options{Recorder: rec.open, Charset: bad})
	if s != nil || code(err) != failure.CodeInternal || !errors.Is(err, rec.closeErr) || strings.Contains(err.Error(), "private") || rec.closes != 1 {
		t.Fatalf("session %v, closes %d, setup failure %v", s != nil, rec.closes, err)
	}
	if err := local.SetDeadline(time.Time{}); err != nil {
		t.Fatalf("setup failure took ownership of the transport: %v", err)
	}
}

func TestRecordingCloseAfterFinalRedaction(t *testing.T) {
	t.Parallel()
	stream, _ := connectortest.Start(t, connectortest.Send("sw1#"))
	g := grammar()
	g.Preparation = nil
	g.Redact = []string{`password (.+)`}
	rec := memoryRecording{closeErr: errors.New("private close error")}
	s, err := terminal.New(stream, g, creds(), terminal.Options{Recorder: rec.open, PromptSettle: -1})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.Login(t.Context()); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			err := s.Close()
			if !errors.Is(err, rec.closeErr) || code(err) != failure.CodeClosed || strings.Contains(err.Error(), "private") {
				t.Errorf("close error = %v", err)
			}
		})
	}
	wg.Wait()
	if rec.closes != 1 || rec.text() != "sw1#" {
		t.Fatalf("recording closed %d times after %d bytes", rec.closes, len(rec.text()))
	}
}
