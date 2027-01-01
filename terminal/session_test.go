package terminal_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"math"
	"net"
	"os"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"go.uber.org/goleak"

	"github.com/gatework/expect"
	"github.com/gatework/net-connector/connectortest"
	"github.com/gatework/net-connector/terminal"
	"github.com/gatework/netops/v2/failure"
	"github.com/gatework/netops/v2/secret"
)

func TestMain(m *testing.M) { goleak.VerifyTestMain(m) }

// grammar is a small IOS-like dialect for engine tests.
func grammar() terminal.Grammar {
	return terminal.Grammar{
		Login: terminal.Login{
			Banner:   []terminal.Rule{{Name: "press_return", Pattern: `Press RETURN to get started\.?`, Reply: terminal.Enter()}},
			Username: []string{`(?i)username:`},
			Password: []string{`(?i)password:`},
			Failed:   []terminal.Signature{terminal.Sig(terminal.ReasonLoginFailed, `(?i)% ?(?:Login invalid|Authentication failed)`)},
			Locked:   []terminal.Signature{terminal.Sig(terminal.ReasonLocked, `(?i)locked`)},
			Expired:  []terminal.Rule{{Name: "password_change", Pattern: `(?i)change now\? ?\[Y/N\]:?`, Reply: terminal.Answer("N")}},
			Timeout:  time.Second,
		},
		Prompts: []terminal.Prompt{
			{Mode: terminal.ModeConfigSub, Expr: terminal.Host + `\(config-[^)]+\)#`},
			{Mode: terminal.ModeConfig, Expr: terminal.Host + `\(config\)#`},
			{Mode: terminal.ModePrivileged, Expr: terminal.Host + `#`},
			{Mode: terminal.ModeUser, Expr: terminal.Host + `>`},
		},
		Privilege:   &terminal.Privilege{Command: "enable", From: terminal.ModeUser, Password: []string{`(?i)password:`}, Failed: []terminal.Signature{terminal.Sig(terminal.ReasonEnableFailed, `% Access denied|% Bad secrets`)}},
		Config:      terminal.ConfigMode{Enter: "configure terminal", Leave: "end"},
		Preparation: []string{"terminal length 0"},
		Pager:       []terminal.Rule{{Name: "more", Pattern: ` ?--More-- ?`, Reply: terminal.Key(" "), Limit: -1}},
		Errors: []terminal.Signature{
			terminal.Sig(terminal.ReasonInvalidInput, `^% Invalid input detected`),
			terminal.Sig(terminal.ReasonIncomplete, `^% Incomplete command`),
		},
		Warnings: []terminal.Signature{terminal.Sig(terminal.ReasonWarning, `^Warning:`)},
		Async:    []string{`^\*?\w{3}\s+\d+ [\d:.]+: %\w+-\d-\w+:`},
		Questions: []string{
			`\[confirm\]`, `\[[Yy](?:es)?/[Nn]o?\]\??:?`, `\?\s*\[[^\]]*\]\??`,
		},
		Rules: []terminal.Rule{
			{Name: "dest_filename", Pattern: `Destination filename \[[^\]]+\]\?`, Reply: terminal.Enter()},
			{Name: "reload", Pattern: `Proceed with reload\? \[confirm\]`, Reply: terminal.Enter(), Risk: terminal.RiskDisruptive},
		},
	}
}

func creds() terminal.Credentials {
	return terminal.Credentials{Username: "admin", Password: secret.New("s3cret"), Enable: secret.New("en4ble")}
}

func session(t *testing.T, script ...connectortest.Step) (*terminal.Session, *connectortest.Device) {
	t.Helper()
	stream, dev := connectortest.Start(t, script...)
	s, err := terminal.New(stream, grammar(), creds(), terminal.Options{Timeout: 2 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s, dev
}

// loggedIn is the dialogue up to a prepared privileged session on sw1.
var loggedIn = []connectortest.Step{
	connectortest.Send("\r\nPress RETURN to get started."),
	connectortest.Reply("\n", "\r\nUser Access Verification\r\n\r\nUsername: "),
	connectortest.Reply("admin\n", "Password: "),
	connectortest.Reply("s3cret\n", "\r\nsw1>"),
	connectortest.Reply("enable\n", "enable\r\nPassword: "),
	connectortest.Reply("en4ble\n", "\r\nsw1#"),
	connectortest.Reply("terminal length 0\n", "terminal length 0\r\nsw1#"),
}

func steps(more ...connectortest.Step) []connectortest.Step {
	return append(append([]connectortest.Step{}, loggedIn...), more...)
}

func code(err error) failure.Code { return failure.Primary(err) }

func TestSensitiveSendLengthsOmittedFromDebugLog(t *testing.T) {
	t.Parallel()
	const command = "description private-example"
	stream, _ := connectortest.Start(t, steps(connectortest.Reply(command+"\n", command+"\r\nsw1#"))...)
	var logs bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	s, err := terminal.New(stream, grammar(), creds(), terminal.Options{Logger: logger.With("app", "suite"), Label: "private-device-label", PromptSettle: -1})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.Login(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Run(t.Context(), terminal.Command{Text: command, Sensitive: true}); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(logs.String(), "private-device-label") || !strings.Contains(logs.String(), "suite") || strings.Contains(logs.String(), command) || strings.Contains(logs.String(), "s3cret") {
		t.Fatal("private text reached session log")
	}
	sends := 0
	for line := range strings.Lines(logs.String()) {
		var event map[string]any
		if err := json.Unmarshal([]byte(line), &event); err != nil {
			t.Fatal(err)
		}
		for _, key := range []string{"bytes", "bytes_in", "bytes_out", "pending", "tail"} {
			if _, ok := event[key]; ok {
				t.Fatalf("sensitive stream metadata %s revealed by debug log", key)
			}
		}
		if event["op"] == string(expect.OpSend) {
			sends++
		}
	}
	if sends < 2 {
		t.Fatal("expected login and command send metadata")
	}
}

func TestLoginEscalatesAndPrepares(t *testing.T) {
	t.Parallel()
	s, _ := session(t, loggedIn...)
	if err := s.Login(t.Context()); err != nil {
		t.Fatal(err)
	}
	if s.Host() != "sw1" || s.Mode() != terminal.ModePrivileged || s.Prompt() != "sw1#" {
		t.Errorf("host %q mode %v prompt %q", s.Host(), s.Mode(), s.Prompt())
	}
}

func TestNewMaxOutputDoesNotOverflow(t *testing.T) {
	t.Parallel()
	stream, _ := connectortest.Start(t, connectortest.Send("sw1#"), connectortest.Reply("show\n", "ok\r\nsw1#"))
	g := grammar()
	g.Preparation = nil
	s, err := terminal.New(stream, g, creds(), terminal.Options{
		MaxOutput: math.MaxInt, PromptSettle: -1,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	if err := s.Login(t.Context()); err != nil {
		t.Fatal(err)
	}
	if r, err := s.Run(t.Context(), terminal.Command{Text: "show"}); err != nil || r.Text() != "ok" {
		t.Fatalf("body = %q, error = %v", r.Text(), err)
	}
}

func TestTranscriptRedactsFromFirstRead(t *testing.T) {
	t.Parallel()
	var rec memoryRecording
	g := grammar()
	g.Redact = []string{`password cipher (\S+)`}
	script := steps()
	script[0].Send = "password cipher startup-secret\r\nlogin secret s3cret" + script[0].Send
	stream, _ := connectortest.Start(t, script...)
	s, err := terminal.New(stream, g, creds(), terminal.Options{Recorder: rec.open, Label: "sw1"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	if err := s.Login(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if rec.label != "sw1" || rec.closes != 1 {
		t.Fatalf("recording label %q, closes %d", rec.label, rec.closes)
	}
	log := rec.text()
	if !strings.Contains(log, "password cipher ") || !strings.Contains(log, "login secret ") {
		t.Fatal("transcript omitted the startup output")
	}
	for _, sensitive := range []string{"startup-secret", "s3cret", "en4ble"} {
		if strings.Contains(log, sensitive) {
			t.Fatal("transcript contains an unmasked secret")
		}
	}
}

func TestSensitiveCommandRecording(t *testing.T) {
	t.Parallel()
	const marker = "fixture-ticket-7295"
	const text = "description " + marker
	var rec memoryRecording
	stream, _ := connectortest.Start(t, steps(
		connectortest.Reply(text+"\n", "description fixture-ti"),
		connectortest.Send("cket-7295\r\naccepted\r\nsw1#"),
	)...)
	s, err := terminal.New(stream, grammar(), creds(), terminal.Options{Recorder: rec.open, Label: "sw1"})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.Login(t.Context()); err != nil {
		t.Fatal(err)
	}
	r, err := s.Run(t.Context(), terminal.Command{Text: text, Sensitive: true})
	if err != nil || r.Command != secret.Mask || r.Raw != "" || !r.OK() || len(r.Body) != 0 {
		t.Fatal("sensitive response lost its verdict or exposed its echo", err)
	}
	fixed, err := grammar().RecordedResponse(terminal.Command{Text: text, Sensitive: true}, r.Body)
	if err != nil || fixed.Command != r.Command || fixed.Text() != r.Text() || fixed.Verdict != r.Verdict {
		t.Fatal("recorded sensitive response differs from live", err)
	}
	encoded, err := json.Marshal(fixed)
	if err != nil || strings.Contains(string(encoded), marker) {
		t.Fatal("serialized response exposed its sensitive command", err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if log := rec.text(); strings.Contains(log, marker) || strings.Contains(log, "accepted") || !strings.Contains(log, expect.Mask) {
		t.Fatal("recording did not protect the sensitive exchange")
	}
}

func TestInterruptedEnableRetiresSession(t *testing.T) {
	for _, want := range []failure.Code{failure.CodeTimeout, failure.CodeCancelled} {
		t.Run(string(want), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s, peer := session(t, steps(
					connectortest.Reply("disable\n", "\r\nsw1>"),
					connectortest.Reply("enable\n", "Password: "),
					connectortest.Reply("en4ble\n", ""),
				)...)
				if err := s.Login(t.Context()); err != nil {
					t.Fatal(err)
				}
				if _, err := s.Run(t.Context(), terminal.Command{Text: "disable"}); err != nil {
					t.Fatal(err)
				}
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				if want == failure.CodeCancelled {
					timer := time.AfterFunc(time.Millisecond, cancel)
					defer timer.Stop()
				}
				_, err := s.Run(ctx, terminal.Command{Text: "show version", Mode: terminal.ModePrivileged, Timeout: time.Second})
				if code(err) != want || !strings.HasSuffix(peer.Received(), "disable\nenable\nen4ble\n") {
					t.Fatalf("interrupted enable: %v", err)
				}
				before := peer.Received()
				_, err = s.Run(t.Context(), terminal.Command{Text: "show clock"})
				if code(err) != failure.CodeClosed || peer.Received() != before {
					t.Errorf("command after interrupted enable: %v", err)
				}
			})
		})
	}
}

func TestCommandTimeoutIncludesAllPages(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, peer := net.Pipe()
		done := make(chan struct{})
		defer func() { peer.Close(); <-done }()
		go func() {
			defer close(done)
			_, _ = io.WriteString(peer, "sw1#")
			if _, err := io.ReadFull(peer, make([]byte, len("show ports\n"))); err != nil {
				return
			}
			for range 3 {
				time.Sleep(400 * time.Millisecond)
				if _, err := io.WriteString(peer, "\r\nport\r\n--More--"); err != nil {
					return
				}
				if _, err := io.ReadFull(peer, make([]byte, 1)); err != nil {
					return
				}
			}
			_, _ = io.WriteString(peer, "\r\nsw1#")
		}()
		g := grammar()
		g.Preparation = nil
		s, err := terminal.New(c, g, creds(), terminal.Options{})
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		if err := s.Login(t.Context()); err != nil {
			t.Fatal(err)
		}
		start := time.Now()
		_, err = s.Run(t.Context(), terminal.Command{Text: "show ports", Timeout: time.Second})
		if code(err) != failure.CodeTimeout || time.Since(start) != time.Second {
			t.Fatalf("elapsed %v, err %v", time.Since(start), err)
		}
	})
}

// deadlineWriter models a socket whose write deadline fires before the context timer.
type deadlineWriter struct{ net.Conn }

func (deadlineWriter) Write([]byte) (int, error) { return 0, os.ErrDeadlineExceeded }

func TestWriteDeadlineRetiresSession(t *testing.T) {
	t.Parallel()
	client, peer := net.Pipe()
	defer peer.Close()
	g := grammar()
	g.Preparation = nil
	s, err := terminal.New(deadlineWriter{client}, g, creds(), terminal.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if _, err := io.WriteString(peer, "sw1#"); err != nil {
		t.Fatal(err)
	}
	if err := s.Login(t.Context()); err != nil {
		t.Fatal(err)
	}
	cmd := terminal.Command{Text: "show clock"}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	r, err := s.Run(ctx, cmd)
	if !errors.Is(err, context.Canceled) || !r.Started.IsZero() || !s.Healthy() {
		t.Fatalf("pre-write cancellation: %+v, %v", r, err)
	}
	r, err = s.Run(t.Context(), cmd)
	we, ok := errors.AsType[*expect.WriteError](err)
	if code(err) != failure.CodeTimeout || !errors.Is(err, os.ErrDeadlineExceeded) || !ok || we.Written != 0 ||
		r.Verdict != terminal.Unanswered || r.Written != 0 || r.Sent || r.Started.IsZero() {
		t.Fatalf("admitted write: %+v, %v", r, err)
	}
	if _, err := s.Run(t.Context(), cmd); code(err) != failure.CodeClosed {
		t.Fatalf("retired session: %v", err)
	}
}

func TestBlockedAbortRetiresSession(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		client, peer := net.Pipe()
		defer peer.Close()
		g := grammar()
		g.Preparation = nil
		s, err := terminal.New(client, g, creds(), terminal.Options{})
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		go func() {
			_, _ = io.WriteString(peer, "sw1#")
			if _, err := io.ReadFull(peer, make([]byte, len("show clock\n"))); err == nil {
				_, _ = io.WriteString(peer, "Continue? [confirm]")
			}
		}()
		if err := s.Login(t.Context()); err != nil {
			t.Fatal(err)
		}
		start := time.Now()
		_, err = s.Run(t.Context(), terminal.Command{Text: "show clock", Timeout: time.Minute})
		if code(err) != failure.CodeInteraction || time.Since(start) != 5*time.Second {
			t.Fatalf("blocked abort took %v, err %v", time.Since(start), err)
		}
	})
}

func TestUnconfirmedPromptRetiresSession(t *testing.T) {
	for _, tc := range []struct {
		name  string
		reply string
		want  failure.Code
	}{
		{"silent", "", failure.CodeTimeout},
		{"abort unanswered", "Proceed? [confirm]", failure.CodeInteraction},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				script := steps(connectortest.Reply("show details\n", tc.reply))
				if tc.reply != "" {
					script = append(script, connectortest.Reply("\x03", ""))
				}
				s, _ := session(t, script...)
				if err := s.Login(t.Context()); err != nil {
					t.Fatal(err)
				}
				_, err := s.Run(t.Context(), terminal.Command{Text: "show details", Timeout: time.Second})
				if code(err) != tc.want {
					t.Fatalf("first command = %v", err)
				}
				_, err = s.Run(t.Context(), terminal.Command{Text: "show clock"})
				if code(err) != failure.CodeClosed {
					t.Errorf("command after loss of prompt = %v", err)
				}
			})
		})
	}
}

func TestLoginSendsEachCredentialOnce(t *testing.T) {
	t.Parallel()
	s, _ := session(t,
		connectortest.Send("Username: "),
		connectortest.Reply("admin\n", "Password: "),
		connectortest.Reply("s3cret\n", "\r\n% Authentication failed\r\n\r\nUsername: "),
	)
	err := s.Login(t.Context())
	if code(err) != failure.CodeAuth || failure.Reason(err) != string(terminal.ReasonLoginFailed) {
		t.Fatalf("err = %v", err)
	}
}

func TestLoginRefusalBeforePrompt(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, message string
		want          failure.Code
	}{
		{name: "refused", message: "% Authentication failed", want: failure.CodeAuth},
		{name: "locked", message: "% Authentication failed\r\nAccount is locked", want: failure.CodeLocked},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			g := grammar()
			g.Preparation = nil
			s := graphSession(t, g, connectortest.Send("Password: "),
				connectortest.Reply("s3cret\n", "\r\n"+tc.message+"\r\nsw1#"))
			if err := s.Login(t.Context()); code(err) != tc.want || s.Healthy() {
				t.Fatalf("login = %v, healthy = %t", err, s.Healthy())
			}
		})
	}
}

func TestLoginSharesOneDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, _ := session(t,
			connectortest.Later(800*time.Millisecond, "Username: "),
			connectortest.Reply("admin\n", "Password: "),
			connectortest.Reply("s3cret\n", ""),
		)
		start := time.Now()
		err := s.Login(t.Context())
		if code(err) != failure.CodeAuth || time.Since(start) != time.Second {
			t.Fatalf("login took %s, error = %v", time.Since(start), err)
		}
	})
}

func TestLoginPreservesCallerDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, _ := session(t, connectortest.Send("Password: "), connectortest.Reply("s3cret\n", ""))
		ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
		defer cancel()
		err := s.Login(ctx)
		if code(err) != failure.CodeTimeout || !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("login error = %v", err)
		}
	})
}

func TestLoginLockoutBeforeBannerQuestion(t *testing.T) {
	t.Parallel()
	s, _ := session(t,
		connectortest.Send("Password: "),
		connectortest.Reply("s3cret\n", "\r\n% The user is locked\r\nChange now? [Y/N]:"),
	)
	err := s.Login(t.Context())
	if code(err) != failure.CodeLocked || failure.Reason(err) != string(terminal.ReasonLocked) {
		t.Fatalf("login error = %v", err)
	}
}

func TestLoginLocked(t *testing.T) {
	t.Parallel()
	s, _ := session(t,
		connectortest.Send("Username: "),
		connectortest.Reply("admin\n", "Password: "),
		connectortest.Reply("s3cret\n", "\r\n% The user is locked\r\nUsername: "),
	)
	if err := s.Login(t.Context()); code(err) != failure.CodeLocked {
		t.Fatalf("err = %v", err)
	}
}

func TestLoginLockoutAtDisconnect(t *testing.T) {
	t.Parallel()
	s, _ := session(t,
		connectortest.Send("Username: "),
		connectortest.Reply("admin\n", "Password: "),
		connectortest.Step{Want: "s3cret\n", Send: "\r\n% The user is locked\r\n", Close: true},
	)
	if err := s.Login(t.Context()); code(err) != failure.CodeLocked || failure.Reason(err) != string(terminal.ReasonLocked) {
		t.Fatalf("login = %v", err)
	}
}

func TestLoginDeclinesPasswordChange(t *testing.T) {
	t.Parallel()
	s, _ := session(t,
		connectortest.Send("Username: "),
		connectortest.Reply("admin\n", "Password: "),
		connectortest.Reply("s3cret\n", "\r\nThe password needs to be changed. Change now? [Y/N]:"),
		connectortest.Reply("N\n", "\r\nsw1#"),
		connectortest.Reply("terminal length 0\n", "terminal length 0\r\nsw1#"),
	)
	if err := s.Login(t.Context()); err != nil {
		t.Fatal(err)
	}
}

func TestEnableFailure(t *testing.T) {
	t.Parallel()
	s, _ := session(t,
		connectortest.Send("Username: "),
		connectortest.Reply("admin\n", "Password: "),
		connectortest.Reply("s3cret\n", "\r\nsw1>"),
		connectortest.Reply("enable\n", "enable\r\nPassword: "),
		connectortest.Reply("en4ble\n", "\r\nPassword: "),
	)
	err := s.Login(t.Context())
	if code(err) != failure.CodeAuth || failure.Reason(err) != string(terminal.ReasonEnableFailed) {
		t.Fatalf("err = %v", err)
	}
}

func TestRunPagerAsyncAndRender(t *testing.T) {
	t.Parallel()
	s, _ := session(t, steps(
		connectortest.Reply("show version\n", "show version\r\nCisco IOS Software\r\n*Nov 19 08:00:01.123: %LINK-3-UPDOWN: Interface Gi1/0/1, changed state to up\r\n --More-- "),
		connectortest.Reply(" ", "\b\b\b\b\b\b\b\b\b\b          \b\b\b\b\b\b\b\b\b\bUptime is 3 weeks\r\nsw1#"),
	)...)
	if err := s.Login(t.Context()); err != nil {
		t.Fatal(err)
	}
	r, err := s.Run(t.Context(), terminal.Command{Text: "show version"})
	if err != nil {
		t.Fatal(err)
	}
	if got, want := r.Text(), "Cisco IOS Software\nUptime is 3 weeks"; got != want {
		t.Errorf("body = %q, want %q", got, want)
	}
	if !r.OK() || len(r.Notices) != 1 || r.Notices[0].Reason != terminal.ReasonAsync {
		t.Errorf("response = %+v", r)
	}
}

func TestRunRejected(t *testing.T) {
	t.Parallel()
	s, _ := session(t, steps(
		connectortest.Reply("show vresion\n", "show vresion\r\n          ^\r\n% Invalid input detected at '^' marker.\r\n\r\nsw1#"),
		connectortest.Reply("show clock\n", "show clock\r\n08:00:00 UTC\r\nsw1#"),
	)...)
	if err := s.Login(t.Context()); err != nil {
		t.Fatal(err)
	}
	r, err := s.Run(t.Context(), terminal.Command{Text: "show vresion"})
	if err != nil || r.OK() || r.Reason() != terminal.ReasonInvalidInput || r.Issues[0].Line != 2 {
		t.Fatalf("rejected: %+v %v", r, err)
	}
	if r, err := s.Run(t.Context(), terminal.Command{Text: "show clock"}); err != nil || !r.OK() {
		t.Fatalf("session not preserved: %+v %v", r, err)
	}
}

func TestRunKeepsFirstOutputLineWithoutEcho(t *testing.T) {
	t.Parallel()
	s, _ := session(t, steps(
		connectortest.Reply("show x\n", "% Invalid input detected: show x\r\nsw1#"),
		connectortest.Reply("show status\n", "show\r\nsw1#"),
		connectortest.Reply("show clock\n", "sw1# show clock\r\nUTC\r\nsw1#"),
	)...)
	if err := s.Login(t.Context()); err != nil {
		t.Fatal(err)
	}
	if r, err := s.Run(t.Context(), terminal.Command{Text: "show x"}); err != nil || r.Reason() != terminal.ReasonInvalidInput {
		t.Fatalf("lost rejection: verdict = %v, error = %v", r.Verdict, err)
	}
	if r, err := s.Run(t.Context(), terminal.Command{Text: "show status"}); err != nil || r.Text() != "show" {
		t.Fatalf("prefix of command: body = %q, error = %v", r.Text(), err)
	}
	if r, err := s.Run(t.Context(), terminal.Command{Text: "show clock"}); err != nil || r.Text() != "UTC" {
		t.Fatalf("prompt-prefixed echo: body = %q, error = %v", r.Text(), err)
	}
}

func TestRunModeTransitions(t *testing.T) {
	t.Parallel()
	s, _ := session(t, steps(
		connectortest.Reply("configure terminal\n", "configure terminal\r\nsw1(config)#"),
		connectortest.Reply("interface Gi1/0/1\n", "interface Gi1/0/1\r\nsw1(config-if)#"),
		connectortest.Reply("end\n", "end\r\nsw1#"),
	)...)
	ctx := t.Context()
	if err := s.Login(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Run(ctx, terminal.Command{Text: "interface Gi1/0/1", Mode: terminal.ModeConfig}); err != nil {
		t.Fatal(err)
	}
	if s.Mode() != terminal.ModeConfigSub {
		t.Fatalf("mode = %v", s.Mode())
	}
	if err := s.Enter(ctx, terminal.ModePrivileged); err != nil || s.Mode() != terminal.ModePrivileged {
		t.Fatalf("leave: %v %v", err, s.Mode())
	}
}

func TestDisruptiveQuestionNeedsAllow(t *testing.T) {
	t.Parallel()
	s, dev := session(t, steps(
		connectortest.Reply("reload\n", "reload\r\nProceed with reload? [confirm]"),
		connectortest.Reply("\x03", "\r\nsw1#"),
	)...)
	if err := s.Login(t.Context()); err != nil {
		t.Fatal(err)
	}
	_, err := s.Run(t.Context(), terminal.Command{Text: "reload"})
	if code(err) != failure.CodeInteraction || failure.Reason(err) != string(terminal.ReasonDisruptive) {
		t.Fatalf("err = %v", err)
	}
	if s.Mode() != terminal.ModePrivileged {
		t.Errorf("session not resynchronized: %v", s.Mode())
	}
	_ = dev
}

func TestUnknownQuestionAborts(t *testing.T) {
	t.Parallel()
	s, _ := session(t, steps(
		connectortest.Reply("clear counters\n", "clear counters\r\nClear \"show interface\" counters on all interfaces [confirm]"),
		connectortest.Reply("\x03", "\r\nsw1#"),
	)...)
	if err := s.Login(t.Context()); err != nil {
		t.Fatal(err)
	}
	_, err := s.Run(t.Context(), terminal.Command{Text: "clear counters"})
	if code(err) != failure.CodeInteraction || failure.Reason(err) != string(terminal.ReasonUnanswered) {
		t.Fatalf("err = %v", err)
	}
}

func save() terminal.Procedure {
	return terminal.Procedure{
		Name:    "save",
		Steps:   []terminal.Command{{Text: "copy running-config startup-config", Timeout: time.Second}},
		Success: []terminal.Signature{terminal.Sig("save_ok", `(?m)^\[OK\]$|(?P<bytes>\d+) bytes copied`)},
		Failure: []terminal.Signature{terminal.Sig("flash_full", `(?i)insufficient (?:flash|space)`)},
	}
}

func TestUnansweredProcedureRetainsDeliveredReplies(t *testing.T) {
	t.Parallel()
	const wire = "copy running-config startup-config\n"
	s, _ := session(t, steps(
		connectortest.Reply(wire, "Destination filename [startup-config]? "),
		connectortest.Hangup("\n"),
	)...)
	if err := s.Login(t.Context()); err != nil {
		t.Fatal(err)
	}
	rec, err := s.Execute(t.Context(), save())
	if code(err) != failure.CodeClosed || rec.Evidence != "" || len(rec.Responses) != 1 || s.Healthy() {
		t.Fatalf("unexpected receipt on disconnect: responses=%d err=%v", len(rec.Responses), err)
	}
	r := rec.Responses[0]
	if !r.Sent || r.Written != len(wire) || r.Verdict != terminal.Unanswered || len(r.Answered) != 1 || r.Answered[0] != "dest_filename" {
		t.Fatalf("lost reply metadata: sent=%v written=%d verdict=%v replies=%v", r.Sent, r.Written, r.Verdict, r.Answered)
	}
	if _, err := s.Execute(t.Context(), save()); code(err) != failure.CodeClosed {
		t.Fatalf("allowed a retry on a broken stream: %v", err)
	}
}

func TestProcedureNeedsEvidence(t *testing.T) {
	t.Parallel()
	ok, _ := session(t, steps(
		connectortest.Reply("copy running-config startup-config\n", "copy running-config startup-config\r\nDestination filename [startup-config]? "),
		connectortest.Reply("\n", "\r\nBuilding configuration...\r\n[OK]\r\nsw1#"),
	)...)
	if err := ok.Login(t.Context()); err != nil {
		t.Fatal(err)
	}
	rec, err := ok.Execute(t.Context(), save())
	if err != nil || rec.Evidence != "save_ok" || rec.Responses[0].Answered[0] != "dest_filename" {
		t.Fatalf("save: %+v %v", rec, err)
	}

	silent, _ := session(t, steps(
		connectortest.Reply("copy running-config startup-config\n", "copy running-config startup-config\r\nsw1#"),
	)...)
	if err := silent.Login(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, err := silent.Execute(t.Context(), save()); code(err) != failure.CodeUnconfirmed {
		t.Fatalf("a bare prompt confirmed the save: %v", err)
	}

	full, _ := session(t, steps(
		connectortest.Reply("copy running-config startup-config\n", "copy running-config startup-config\r\n%Error: Insufficient flash space\r\nsw1#"),
	)...)
	if err := full.Login(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, err := full.Execute(t.Context(), save()); code(err) != failure.CodeRejected || failure.Reason(err) != "flash_full" {
		t.Fatalf("err = %v", err)
	}
}

func TestDecodeGB18030(t *testing.T) {
	t.Parallel()
	// "描述" in GB18030.
	s, _ := session(t, steps(
		connectortest.Reply("show description\n", "show description\r\n\xc3\xe8\xca\xf6\r\nsw1#"),
	)...)
	if err := s.Login(t.Context()); err != nil {
		t.Fatal(err)
	}
	r, err := s.Run(t.Context(), terminal.Command{Text: "show description"})
	if err != nil || r.Text() != "描述" || r.Encoding != "gb18030" {
		t.Fatalf("%q %q %v", r.Text(), r.Encoding, err)
	}
}

func TestBusy(t *testing.T) {
	t.Parallel()
	s, _ := session(t, steps(
		connectortest.Reply("show slow\n", ""),
	)...)
	if err := s.Login(t.Context()); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() {
		_, err := s.Run(ctx, terminal.Command{Text: "show slow"})
		done <- err
	}()
	time.Sleep(100 * time.Millisecond)
	if _, err := s.Run(t.Context(), terminal.Command{Text: "show clock"}); code(err) != failure.CodeBusy {
		t.Errorf("concurrent run: %v", err)
	}
	cancel()
	if err := <-done; code(err) != failure.CodeCancelled {
		t.Errorf("cancelled run: %v", err)
	}
}

func TestCommandValidation(t *testing.T) {
	t.Parallel()
	s, _ := session(t)
	for _, text := range []string{"", "show\nreload", "show\x1b[2J"} {
		if _, err := s.Run(t.Context(), terminal.Command{Text: text}); code(err) != failure.CodeInvalid {
			t.Errorf("%q: %v", text, err)
		}
	}
}

// TestRunOutputLimit checks that an oversized response fails with
// CodeLimit across pages, and that the session resynchronizes.
func TestRunOutputLimit(t *testing.T) {
	t.Parallel()
	page := strings.Repeat("interface GigabitEthernet1/0/1\r\n", 4)
	stream, _ := connectortest.Start(t, steps(
		connectortest.Reply("show run\n", "show run\r\n"+page+" --More-- "),
		connectortest.Reply(" ", page+" --More-- "),
		connectortest.Reply("\x03", "\r\nsw1#"),
		connectortest.Reply("show clock\n", "show clock\r\n08:00:00 UTC\r\nsw1#"),
	)...)
	s, err := terminal.New(stream, grammar(), creds(), terminal.Options{Timeout: 2 * time.Second, MaxOutput: 200})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	if err := s.Login(t.Context()); err != nil {
		t.Fatal(err)
	}
	over, err := s.Run(t.Context(), terminal.Command{Text: "show run"})
	if code(err) != failure.CodeLimit || !errors.Is(err, expect.ErrOutputLimit) ||
		!over.Sent || over.Written != len("show run\n") || over.Verdict != terminal.Unanswered || over.Raw != "" {
		t.Fatalf("limit: sent=%v written=%d verdict=%v err=%v", over.Sent, over.Written, over.Verdict, err)
	}
	r, err := s.Run(t.Context(), terminal.Command{Text: "show clock"})
	if err != nil || r.Text() != "08:00:00 UTC" {
		t.Fatalf("after limit: %q, %v", r.Text(), err)
	}
}

func TestNegativeDialogueLimits(t *testing.T) {
	t.Parallel()
	for _, d := range []terminal.Command{{Text: "show", Timeout: -1}, {Text: "show", Idle: -1}} {
		if d.Validate() == nil {
			t.Error("command accepted a negative duration")
		}
		sc := terminal.Script{Name: "probe", Steps: []terminal.ScriptStep{{Send: "show clock"}, {Send: d.Text, Timeout: d.Timeout, Idle: d.Idle}}}
		if sc.Validate() == nil {
			t.Error("script accepted a negative duration")
		}
	}
}

func TestSessionRejectsNegativeLimits(t *testing.T) {
	t.Parallel()
	for _, opts := range []terminal.Options{{Timeout: -1}, {MaxOutput: -1}} {
		client, peer := net.Pipe()
		s, err := terminal.New(client, grammar(), creds(), opts)
		_ = peer.Close()
		_ = client.Close()
		if s != nil {
			_ = s.Close()
		}
		if code(err) != failure.CodeInvalid {
			t.Errorf("negative session limit: %v", err)
		}
	}
}

func TestScriptPageBudget(t *testing.T) {
	t.Parallel()
	page := strings.Repeat("interface GigabitEthernet1/0/1\r\n", 4)
	s, _ := session(t, steps(
		connectortest.Reply("show run\n", "show run\r\n"+page+" --More-- "),
		connectortest.Reply(" ", page+" --More-- "),
		connectortest.Reply("\x03", "\r\nsw1#"),
		connectortest.Reply("show run\n", "show run\r\n"+page+page+"sw1#"),
	)...)
	if err := s.Login(t.Context()); err != nil {
		t.Fatal(err)
	}
	sc := terminal.Script{Name: "collect", Steps: []terminal.ScriptStep{
		{Send: "show run", MaxOutput: 200, Continue: true},
		{Send: "show clock", MaxOutput: -1},
	}}
	if res, err := s.RunScript(t.Context(), sc); code(err) != failure.CodeInvalid || len(res.Steps) != 0 {
		t.Fatalf("invalid later limit: %v, steps %d", err, len(res.Steps))
	}
	sc.Steps[1].MaxOutput = 0
	res, err := s.RunScript(t.Context(), sc)
	if !errors.Is(err, expect.ErrOutputLimit) || code(err) != failure.CodeLimit || len(res.Steps) != 1 || res.Failed != 1 {
		t.Fatalf("paging limit: %v, steps %d", err, len(res.Steps))
	}
	if r := res.Steps[0].Response; !r.Sent || r.Raw != "" || r.Verdict != terminal.Unanswered {
		t.Fatal("lost receipt or exposed incomplete output")
	}
	sc.Steps = sc.Steps[:1]
	sc.Steps[0].MaxOutput = 0
	if res, err = s.RunScript(t.Context(), sc); err != nil || len(res.Steps) != 1 || len(res.Steps[0].Response.Raw) <= 200 {
		t.Fatalf("inherited limit after resync: %v", err)
	}
}
