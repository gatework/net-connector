package terminal_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gatework/expect"
	"github.com/gatework/net-connector/connectortest"
	"github.com/gatework/net-connector/terminal"
	"github.com/gatework/netops/v2/failure"
)

func TestAbortRequiresFreshPrompt(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, reply string
		echo, reuse bool
	}{
		{"unsettled prompt", "", false, false},
		{"missing echo", "", true, false},
		{"new prompt", "\r\nsw1#", false, true},
		{"new prompt after missing echo", "\r\nsw1#", true, true},
		{"oversized recovery", strings.Repeat("x", 65) + "\r\nsw1#", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				g := grammar()
				g.Preparation, g.EchoSync = nil, tc.echo
				script := []connectortest.Step{
					connectortest.Send("sw1#"),
					connectortest.Reply("show clock\n", "sw1#"),
					connectortest.Reply("\x03", tc.reply),
				}
				if tc.reuse {
					script = append(script, connectortest.Reply("show next\n", "show next\r\nok\r\nsw1#"))
				}
				stream, dev := connectortest.Start(t, script...)
				var attempts, results, rechecks int
				var recovery failure.Code
				s, err := terminal.New(stream, g, creds(), terminal.Options{
					MaxOutput: 64,
					Recheck: func(context.Context) error {
						rechecks++
						return nil
					},
					Observe: func(_ context.Context, ev terminal.Event) {
						if ev.Kind == terminal.Abort {
							attempts++
						}
						if ev.Kind == terminal.Resync {
							results++
							recovery = ev.Failure
						}
					},
				})
				if err != nil {
					t.Fatal(err)
				}
				defer s.Close()
				if err := s.Login(t.Context()); err != nil {
					t.Fatal(err)
				}
				// Idle expires before PromptSettle. With EchoSync the prompt
				// is held by the echo stage instead of the response stage.
				r, err := s.Run(t.Context(), terminal.Command{Text: "show clock", Idle: 10 * time.Millisecond})
				if failure.Reason(err) != string(terminal.ReasonStalled) || !r.Sent || r.Written != len("show clock\n") ||
					!errors.Is(err, expect.ErrIdleTimeout) || errors.Is(err, expect.ErrNoEcho) != tc.echo {
					t.Fatalf("lost command receipt or failure: %+v, %v", r.WriteReceipt, err)
				}
				wantRecovery := failure.CodeClosed
				if tc.reuse {
					wantRecovery = failure.CodeUnset
				}
				if s.Healthy() != tc.reuse || attempts != 1 || results != 1 || recovery != wantRecovery {
					t.Fatalf("healthy=%t aborts=%d resyncs=%d recovery=%v", s.Healthy(), attempts, results, recovery)
				}
				if dev.Received() != "show clock\n\x03" || rechecks != 1 {
					t.Fatalf("rechecks=%d or unexpected abort bytes", rechecks)
				}
				next, err := s.Run(t.Context(), terminal.Command{Text: "show next"})
				if tc.reuse {
					if err != nil || next.Text() != "ok" {
						t.Fatalf("next command: %v", err)
					}
				} else if code(err) != failure.CodeClosed || dev.Received() != "show clock\n\x03" {
					t.Fatalf("session reused after failed recovery: %v", err)
				}
			})
		})
	}
}

func TestAbortRechecksPendingInput(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"mode changed", "role changed", "input arrived", "cancelled", "oversized input"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				g := grammar()
				g.Preparation = nil
				before := "sw1#"
				if mode == "mode changed" {
					before = "sw1(config)#"
				}
				if mode == "oversized input" {
					before = strings.Repeat("x", 65)
				}
				script := []connectortest.Step{connectortest.Send("sw1#"), connectortest.Reply("show clock\n", before)}
				if mode == "input arrived" {
					script = append(script, connectortest.Later(20*time.Millisecond, "\r\nsw1#"))
				}
				stream, dev := connectortest.Start(t, script...)
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				var aborting bool
				s, err := terminal.New(stream, g, creds(), terminal.Options{
					MaxOutput: 64,
					Recheck: func(context.Context) error {
						if mode == "role changed" {
							return errors.New("role changed")
						}
						return nil
					},
					Observe: func(_ context.Context, ev terminal.Event) {
						if ev.Kind == terminal.Abort {
							aborting = true
							if mode == "cancelled" {
								cancel()
							}
						}
					},
					PromptChanged: func(context.Context) {
						if aborting && mode == "input arrived" {
							time.Sleep(25 * time.Millisecond)
						}
					},
				})
				if err != nil {
					t.Fatal(err)
				}
				defer s.Close()
				if err := s.Login(t.Context()); err != nil {
					t.Fatal(err)
				}
				_, err = s.Run(ctx, terminal.Command{Text: "show clock", Idle: 10 * time.Millisecond})
				if !aborting || !errors.Is(err, expect.ErrIdleTimeout) || s.Healthy() || dev.Received() != "show clock\n" {
					t.Fatalf("abort after stale input: healthy=%t, err=%v", s.Healthy(), err)
				}
				if mode == "mode changed" && s.Mode() != terminal.ModeConfig {
					t.Fatalf("missed mode transition: %v", s.Mode())
				}
			})
		})
	}
}
