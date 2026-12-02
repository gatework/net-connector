package terminal_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gatework/expect/record"
	"github.com/gatework/net-connector/connectortest"
	"github.com/gatework/net-connector/terminal"
)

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

// TestReplayRegression records a session against a scripted device, then
// runs the same workflow against the recording alone: a transcript taken
// on real equipment can be kept as a regression test this way.
func TestReplayRegression(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := record.DefaultConfig()
	c.Dir = dir
	rec, err := record.New(c)
	if err != nil {
		t.Fatal(err)
	}
	stream, _ := connectortest.Start(t, steps(
		connectortest.Reply("show version\n", "show version\r\nCisco IOS Software\r\n --More-- "),
		connectortest.Reply(" ", "\b\b\b\b\b\b\b\b\b\b          \b\b\b\b\b\b\b\b\b\bUptime is 3 weeks\r\nsw1#"),
		connectortest.Reply("show clock\n", "show clock\r\n10:00:00 UTC\r\nsw1#"),
	)...)
	s, err := terminal.New(stream, grammar(), creds(), terminal.Options{Timeout: 2 * time.Second, Recorder: rec})
	if err != nil {
		t.Fatal(err)
	}
	want := workflow(t, s)
	_ = s.Close()

	casts, _ := filepath.Glob(filepath.Join(dir, "*", "*.cast"))
	if len(casts) != 1 {
		t.Fatalf("casts %v", casts)
	}
	b, err := os.ReadFile(casts[0])
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b), "s3cret") || strings.Contains(string(b), "en4ble") {
		t.Fatal("the transcript holds a credential")
	}

	replayed, _ := connectortest.Replay(t, casts[0])
	rs, err := terminal.New(replayed, grammar(), creds(), terminal.Options{Timeout: 2 * time.Second, Recorder: record.Disabled()})
	if err != nil {
		t.Fatal(err)
	}
	got := workflow(t, rs)
	_ = rs.Close()
	if strings.Join(got, "|") != strings.Join(want, "|") || want[0] != "Cisco IOS Software\nUptime is 3 weeks" {
		t.Fatalf("replayed %q, recorded %q", got, want)
	}
}
