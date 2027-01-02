package terminal_test

import (
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"golang.org/x/text/encoding/simplifiedchinese"

	"github.com/gatework/net-connector/connectortest"
	"github.com/gatework/net-connector/terminal"
	"github.com/gatework/netops/v2/failure"
)

// TestRunPromptCutAtReadBoundary sends output that ends in a prompt-like
// string in one write and the rest in the next: the settled prompt waits
// for the real one instead of truncating the response.
func TestRunPromptCutAtReadBoundary(t *testing.T) {
	t.Parallel()
	// The second frame must precede the quiet period even on a busy host.
	synctest.Test(t, testRunPromptCutAtReadBoundary)
}

func testRunPromptCutAtReadBoundary(t *testing.T) {
	stream, _ := connectortest.Start(t, steps(
		connectortest.Reply("show banner motd\n", "show banner motd\r\nAuthorized access only.\r\nsw1#"),
		connectortest.Later(20*time.Millisecond, " is monitored by the NOC.\r\nsw1#"),
		connectortest.Reply("show clock\n", "show clock\r\n10:00:00 UTC\r\nsw1#"),
	)...)
	s, err := terminal.New(stream, grammar(), creds(), terminal.Options{Timeout: 2 * time.Second, PromptSettle: 200 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	if err := s.Login(t.Context()); err != nil {
		t.Fatal(err)
	}
	r, err := s.Run(t.Context(), terminal.Command{Text: "show banner motd"})
	if err != nil {
		t.Fatal(err)
	}
	if got, want := r.Text(), "Authorized access only.\nsw1# is monitored by the NOC."; got != want {
		t.Fatalf("banner = %q, want %q", got, want)
	}
	r, err = s.Run(t.Context(), terminal.Command{Text: "show clock"})
	if err != nil || r.Text() != "10:00:00 UTC" {
		t.Fatalf("next command answered by %q, %v", r.Text(), err)
	}
}

// TestRunLateOutputDoesNotAnswerNextCommand leaves an asynchronous message
// and a redrawn prompt behind a command: whether they join its response or
// arrive after it, the next command gets its own answer.
func TestRunLateOutputDoesNotAnswerNextCommand(t *testing.T) {
	t.Parallel()
	synctest.Test(t, testRunLateOutputDoesNotAnswerNextCommand)
}

func testRunLateOutputDoesNotAnswerNextCommand(t *testing.T) {
	s, _ := session(t, steps(
		connectortest.Reply("show clock\n", "show clock\r\n10:00:00 UTC\r\nsw1#"),
		connectortest.Later(150*time.Millisecond, "\r\n*Nov 24 10:00:01.123: %LINK-3-UPDOWN: Interface Gi1/0/1, changed state to up\r\nsw1#"),
		connectortest.Reply("show version\n", "show version\r\nCisco IOS Software\r\nsw1#"),
	)...)
	if err := s.Login(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Run(t.Context(), terminal.Command{Text: "show clock"}); err != nil {
		t.Fatal(err)
	}
	time.Sleep(400 * time.Millisecond) // the late output arrives meanwhile
	r, err := s.Run(t.Context(), terminal.Command{Text: "show version"})
	if err != nil || r.Text() != "Cisco IOS Software" {
		t.Fatalf("show version answered by %q, %v", r.Text(), err)
	}
}

// TestRunEchoSync synchronizes on the echo: a stale prompt pending at the
// send does not answer the command.
func TestRunEchoSync(t *testing.T) {
	t.Parallel()
	synctest.Test(t, testRunEchoSync)
}

func testRunEchoSync(t *testing.T) {
	g := grammar()
	g.EchoSync = true
	stream, _ := connectortest.Start(t, steps(
		connectortest.Reply("show clock\n", "show clock\r\n10:00:00 UTC\r\nsw1#"),
		connectortest.Later(150*time.Millisecond, "\r\nsw1#"),
		connectortest.Reply("show version\n", "show version\r\nCisco IOS Software\r\nsw1#"),
	)...)
	s, err := terminal.New(stream, g, creds(), terminal.Options{Timeout: 2 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	if err := s.Login(t.Context()); err != nil {
		t.Fatal(err)
	}
	// The redrawn prompt joins this response or stays pending, by timing.
	if _, err := s.Run(t.Context(), terminal.Command{Text: "show clock"}); err != nil {
		t.Fatal(err)
	}
	time.Sleep(400 * time.Millisecond)
	r, err := s.Run(t.Context(), terminal.Command{Text: "show version"})
	if err != nil || r.Text() != "Cisco IOS Software" {
		t.Fatalf("show version answered by %q, %v", r.Text(), err)
	}
}

// TestHangupFailsFast: after the device hangs up the session reports
// unhealthy and the next command fails without being sent.
func TestHangupFailsFast(t *testing.T) {
	t.Parallel()
	s, _ := session(t, steps(connectortest.Step{Close: true})...)
	if err := s.Login(t.Context()); err != nil {
		t.Fatal(err)
	}
	select {
	case <-s.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("Done not closed after the device hung up")
	}
	if s.Healthy() {
		t.Fatal("healthy after hangup")
	}
	if _, err := s.Run(t.Context(), terminal.Command{Text: "show clock"}); code(err) != failure.CodeClosed {
		t.Fatalf("got %v, want CodeClosed", err)
	}
}

// TestRunCharsetGB18030 declares a GB18030 device: its Chinese output and
// confirmation decode, and the response reports the charset.
func TestRunCharsetGB18030(t *testing.T) {
	t.Parallel()
	gb := func(s string) string {
		b, err := simplifiedchinese.GB18030.NewEncoder().String(s)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	stream, _ := connectortest.Start(t, steps(
		connectortest.Reply("show clock\n", gb("show clock\r\n当前时间 10:00\r\nsw1#")),
	)...)
	s, err := terminal.New(stream, grammar(), creds(), terminal.Options{Timeout: 2 * time.Second, Charset: simplifiedchinese.GB18030})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	if err := s.Login(t.Context()); err != nil {
		t.Fatal(err)
	}
	r, err := s.Run(t.Context(), terminal.Command{Text: "show clock"})
	if err != nil || r.Text() != "当前时间 10:00" || !strings.EqualFold(r.Encoding, "gb18030") {
		t.Fatalf("got %q (%s), %v", r.Text(), r.Encoding, err)
	}
}

// TestRunColoredPrompt matches a prompt wrapped in color codes.
func TestRunColoredPrompt(t *testing.T) {
	t.Parallel()
	s, _ := session(t, steps(
		connectortest.Reply("show clock\n", "show clock\r\n10:00:00 UTC\r\n\x1b[1;32msw1#\x1b[0m"),
	)...)
	if err := s.Login(t.Context()); err != nil {
		t.Fatal(err)
	}
	r, err := s.Run(t.Context(), terminal.Command{Text: "show clock"})
	if err != nil || r.Text() != "10:00:00 UTC" || s.Prompt() != "sw1#" {
		t.Fatalf("got %q prompt %q, %v", r.Text(), s.Prompt(), err)
	}
}
