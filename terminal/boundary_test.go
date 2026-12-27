package terminal_test

import (
	"context"
	"io"
	"net"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gatework/net-connector/connectortest"
	"github.com/gatework/net-connector/terminal"
	"github.com/gatework/netops/v2/failure"
	"github.com/gatework/netops/v2/secret"
)

func TestZeroResponseHasNoVerdict(t *testing.T) {
	t.Parallel()
	if (terminal.Response{}).OK() {
		t.Fatal("missing response cannot prove acceptance")
	}
}

func TestScriptFailedCaptureForgetsEarlierBinding(t *testing.T) {
	t.Parallel()
	for _, capture := range []string{`(?P<port>eth[0-9]+)`, `(?P<port>eth[0-9]+)|(?P<other>missing)`} {
		t.Run(capture, func(t *testing.T) {
			t.Parallel()
			s, _ := session(t, steps(
				connectortest.Reply("status\n", "missing\r\nsw1#"),
				connectortest.Reply("show clock\n", "now\r\nsw1#"),
			)...)
			if err := s.Login(t.Context()); err != nil {
				t.Fatal(err)
			}
			res, err := s.RunScript(t.Context(), terminal.Script{
				Name: "discover", Vars: map[string]string{"port": "old"},
				Steps: []terminal.ScriptStep{
					{Send: "status", Capture: []terminal.Signature{terminal.Sig("port", capture)}, Continue: true},
					{Send: "show clock"},
					{Send: "select {{.port}}"},
				},
			})
			if code(err) != failure.CodeUnconfirmed || res.Vars["port"] != "" || len(res.Steps) != 3 || res.Steps[2].Response.Sent || !s.Healthy() {
				t.Fatalf("err=%v, port=%q, steps=%d, healthy=%t", err, res.Vars["port"], len(res.Steps), s.Healthy())
			}
		})
	}
}

type inspectedStream struct {
	net.Conn
	sent strings.Builder
}

func (w *inspectedStream) Write(p []byte) (int, error) {
	w.sent.Write(p)
	return w.Conn.Write(p)
}

// A second frame arrives after matching, during a synchronous observer.
// The next write must never turn an expired answer into a CLI command.
func TestExpiredReplies(t *testing.T) {
	for _, tc := range []struct {
		name, question, late string
		kind                 terminal.EventKind
		script               bool
	}{
		{name: "script", question: "Destination?", late: "\r\nsw1#", kind: terminal.Question, script: true},
		{name: "automatic", question: "Destination filename [sw1.cfg]?", late: "\r\nsw1#", kind: terminal.Question},
		{name: "pager", question: "--More--", late: "\r\nsw1#", kind: terminal.Page},
		{name: "other question", question: "Destination?", late: "\r\nProceed?", kind: terminal.Question, script: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				c, peer := net.Pipe()
				defer peer.Close()
				w := &inspectedStream{Conn: c}
				g := grammar()
				g.Preparation = nil
				s, err := terminal.New(w, g, creds(), terminal.Options{
					Timeout: time.Second,
					Observe: func(_ context.Context, ev terminal.Event) {
						if ev.Kind == tc.kind {
							if _, err := io.WriteString(peer, tc.late); err != nil {
								t.Error(err)
							}
							synctest.Wait()
						}
					},
				})
				if err != nil {
					t.Fatal(err)
				}
				defer s.Close()
				const cmd = "collect"
				go func() {
					_, _ = io.WriteString(peer, "sw1#")
					_, _ = io.ReadFull(peer, make([]byte, len(cmd)+1))
					_, _ = io.WriteString(peer, tc.question)
				}()
				if err = s.Login(t.Context()); err != nil {
					t.Fatal(err)
				}
				var first terminal.Response
				if tc.script {
					var res terminal.ScriptResult
					res, err = s.RunScript(t.Context(), terminal.Script{Name: "copy", Steps: []terminal.ScriptStep{
						{Send: cmd, Until: []terminal.Signature{terminal.Sig("destination", `Destination\?`)}},
						{Send: "answer"},
					}})
					if len(res.Steps) == 0 {
						t.Fatalf("no script steps: %v", err)
					}
					first = res.Steps[0].Response
				} else {
					first, err = s.Run(t.Context(), terminal.Command{Text: cmd})
				}
				if failure.Reason(err) != "input_changed" || !first.Sent || w.sent.String() != cmd+"\n" || s.Healthy() != strings.HasSuffix(tc.late, "sw1#") {
					t.Fatalf("error=%v, original sent=%t, healthy=%t, writes=%q", err, first.Sent, s.Healthy(), w.sent.String())
				}
			})
		})
	}
}

func TestProcedureValidatesCaptureOrderBeforeFirstWrite(t *testing.T) {
	t.Parallel()
	p := terminal.Procedure{
		Name: "late_capture",
		Steps: []terminal.Command{
			{Text: "prepare"},
			{Text: "use {file}"},
			{Text: "discover", Capture: []terminal.Signature{terminal.Sig("got", `file=(?P<file>\S+)`)}},
		},
		Success: []terminal.Signature{terminal.Sig("ok", "done")},
	}
	if err := p.Validate(); err == nil {
		t.Fatal("accepted a reference to a future capture")
	}
}

func TestProcedureDoesNotReuseMissingOutput(t *testing.T) {
	t.Parallel()
	s, _ := session(t, steps(connectortest.Reply("discover\n", "file=one\r\nsw1#"), connectortest.Reply("refresh one\n", "other=two\r\nsw1#"))...)
	if err := s.Login(t.Context()); err != nil {
		t.Fatal(err)
	}
	file := terminal.Sig("got", `file=(?P<file>\S+)`)
	p := terminal.Procedure{
		Name: "refresh",
		Steps: []terminal.Command{
			{Text: "discover", Capture: []terminal.Signature{file}},
			{Text: "refresh {file}", Capture: []terminal.Signature{file, terminal.Sig("alternative", `other=(?P<other>\S+)`)}},
			{Text: "use {file}"},
		},
		Success: []terminal.Signature{terminal.Sig("ok", "done")},
	}
	rec, err := s.Execute(t.Context(), p)
	if code(err) != failure.CodeUnconfirmed || failure.Reason(err) != string(terminal.ReasonNoCapture) || len(rec.Responses) != 2 {
		t.Fatalf("responses=%d, err=%v", len(rec.Responses), err)
	}
}

func TestScriptPlanKeepsSourceStepsAndBindings(t *testing.T) {
	t.Parallel()
	sc := terminal.Script{Name: "probe", Vars: map[string]string{"key": "clock"}, Steps: []terminal.ScriptStep{
		{Send: "query {{.key}}", Capture: []terminal.Signature{terminal.Sig("timezone", `zone=(?P<key>\w+)`)}},
		{Send: "copy", Until: []terminal.Signature{terminal.Sig("next", `Destination\?`)}},
		{Send: "answer"},
		{Send: "use {{.key}}", Sensitive: true},
		{Send: "check", Sensitive: true, Rules: []terminal.Rule{{Name: "confirm", Pattern: "Confirm:", Reply: terminal.Answer("Y")}}},
	}}
	plan, err := sc.Compile()
	if err != nil {
		t.Fatal(err)
	}
	sc.Steps[4].Rules[0].Reply.Text = "changed"
	sc.Vars["key"] = "edited"
	checks := plan.Checks()
	if len(checks) != 3 || checks[0].Step != 1 || checks[1].Step != 2 || checks[2].Step != 5 || checks[2].Text != secret.Mask || checks[0].Text != "query clock" {
		t.Fatalf("checks: %+v", checks)
	}
	checks[0].Text = "edited"
	var checked []string
	if err := plan.ValidateCommands(func(cmd terminal.Command) error {
		checked = append(checked, cmd.Text)
		if len(cmd.Rules) > 0 {
			cmd.Rules[0].Reply.Text = "edited"
		}
		return nil
	}); err != nil || !slices.Equal(checked, []string{"query clock", "copy", "check"}) {
		t.Fatalf("static=%v err=%v", checked, err)
	}
	for range 2 {
		stream, _ := connectortest.Start(t,
			connectortest.Send("sw1#"),
			connectortest.Reply("query clock\n", "zone=UTC\r\nsw1#"),
			connectortest.Reply("copy\n", "Destination?"),
			connectortest.Reply("answer\n", "done\r\nsw1#"),
			connectortest.Reply("use UTC\n", "used\r\nsw1#"),
			connectortest.Reply("check\n", "Confirm:"),
			connectortest.Reply("Y\n", "done\r\nsw1#"),
			connectortest.Reply("show clock\n", "done\r\nsw1#"),
		)
		g := grammar()
		g.Preparation = nil
		var guarded, events []int
		var raw []string
		s, err := terminal.New(stream, g, creds(), terminal.Options{
			PromptSettle: -1,
			ValidateCommand: func(_ context.Context, cmd terminal.Command) error {
				raw = append(raw, cmd.Text)
				if len(cmd.Rules) > 0 {
					cmd.Rules[0].Reply.Text = "edited"
				}
				return nil
			},
			Guard: func(_ context.Context, c terminal.CommandCheck) error {
				guarded = append(guarded, c.Step)
				if c.Sensitive && c.Text != secret.Mask {
					t.Error("policy received unmasked text")
				}
				return nil
			},
			Observe: func(_ context.Context, e terminal.Event) {
				if e.Kind == terminal.CommandStart {
					events = append(events, e.Step)
				}
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = s.Close() })
		if err := s.Login(t.Context()); err != nil {
			t.Fatal(err)
		}
		res, err := s.RunScriptPlan(t.Context(), plan)
		if err != nil || res.Vars["key"] != "UTC" {
			t.Fatalf("err=%v, key=%q", err, res.Vars["key"])
		}
		res.Vars["key"] = "changed"
		if _, err := s.Run(t.Context(), terminal.Command{Text: "show clock"}); err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(guarded, []int{1, 2, 4, 5, 0}) || !slices.Equal(events, []int{1, 2, 3, 4, 5, 0}) || !slices.Equal(raw, []string{"query clock", "copy", "use UTC", "check"}) {
			t.Fatalf("guards=%v, events=%v, commands=%v", guarded, events, raw)
		}
	}
}

func TestProcedureModeConstraints(t *testing.T) {
	t.Parallel()
	const config = terminal.ModeConfig
	proof := []terminal.Signature{terminal.Sig("accepted", `done`)}
	t.Run("no implicit reentry", func(t *testing.T) {
		t.Parallel()
		s, _ := session(t, loggedIn...)
		if err := s.Login(t.Context()); err != nil {
			t.Fatal(err)
		}
		rec, err := s.Execute(t.Context(), terminal.Procedure{Name: "commit", Steps: []terminal.Command{{Text: "commit", Mode: config, RequireMode: config}}, Success: proof})
		if code(err) != failure.CodeProtocol || failure.Reason(err) != "unexpected_mode" || len(rec.Responses) != 0 || !s.Healthy() {
			t.Fatalf("rec=%+v, err=%v", rec, err)
		}
	})
	t.Run("no continuation after drift", func(t *testing.T) {
		t.Parallel()
		s, _ := session(t, steps(connectortest.Reply("edit\n", "done\r\nsw1#"))...)
		if err := s.Login(t.Context()); err != nil {
			t.Fatal(err)
		}
		rec, err := s.Execute(t.Context(), terminal.Procedure{Name: "edit", Steps: []terminal.Command{{Text: "edit", ExpectMode: config}, {Text: "commit", Mode: config}}, Evidence: map[int]terminal.StepEvidence{0: {Success: proof}}})
		if code(err) != failure.CodeProtocol || failure.Reason(err) != "unexpected_mode" || len(rec.Responses) != 1 || rec.Evidence != "accepted" {
			t.Fatalf("rec=%+v, err=%v", rec, err)
		}
	})
	t.Run("positive final receipt", func(t *testing.T) {
		t.Parallel()
		s, _ := session(t, steps(connectortest.Reply("save\n", "done\r\nsw1#"))...)
		if err := s.Login(t.Context()); err != nil {
			t.Fatal(err)
		}
		rec, err := s.Execute(t.Context(), terminal.Procedure{Name: "save", Steps: []terminal.Command{{Text: "save", ExpectMode: config}}, Success: proof})
		if code(err) != failure.CodeProtocol || rec.Evidence != "accepted" || len(rec.Responses) != 1 || !rec.Responses[0].Sent {
			t.Fatalf("rec=%+v, err=%v", rec, err)
		}
	})
	t.Run("unknown later mode", func(t *testing.T) {
		t.Parallel()
		s, _ := session(t, loggedIn...)
		if err := s.Login(t.Context()); err != nil {
			t.Fatal(err)
		}
		rec, err := s.Execute(t.Context(), terminal.Procedure{Name: "commit", Steps: []terminal.Command{{Text: "first"}, {Text: "commit", RequireMode: "other"}}, Success: proof})
		if code(err) != failure.CodeUnsupported || len(rec.Responses) != 0 {
			t.Fatalf("rec=%+v, err=%v", rec, err)
		}
	})
}

func TestExpiredCredentialPrompt(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, peer := net.Pipe()
		defer peer.Close()
		w := &inspectedStream{Conn: c}
		s, err := terminal.New(w, grammar(), creds(), terminal.Options{
			Timeout: time.Second,
			Observe: func(_ context.Context, ev terminal.Event) {
				if ev.Kind == terminal.PasswordPrompt {
					if _, err := io.WriteString(peer, "\r\nsw1#"); err != nil {
						t.Error(err)
					}
					synctest.Wait()
				}
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		go func() { _, _ = io.WriteString(peer, "Password: ") }()
		err = s.Login(t.Context())
		if code(err) != failure.CodeProtocol || failure.Reason(err) != "input_changed" || w.sent.Len() != 0 || s.Healthy() {
			t.Fatalf("error=%v, bytes sent=%d, healthy=%t", err, w.sent.Len(), s.Healthy())
		}
	})
}

func TestScriptRejectBeforeModeEntry(t *testing.T) {
	t.Parallel()
	stream, _ := connectortest.Start(t, connectortest.Send("sw1#"), connectortest.Reply("query\n", "zone=UTC\r\nsw1#"))
	g := grammar()
	g.Preparation = nil
	s, err := terminal.New(stream, g, creds(), terminal.Options{
		PromptSettle: -1,
		ValidateCommand: func(_ context.Context, cmd terminal.Command) error {
			if cmd.Text == "use UTC" {
				return failure.New(failure.CodeUnsupported, "terminal: test")
			}
			return nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.Login(t.Context()); err != nil {
		t.Fatal(err)
	}
	res, err := s.RunScript(t.Context(), terminal.Script{Name: "probe", Steps: []terminal.ScriptStep{
		{Send: "query", Capture: []terminal.Signature{terminal.Sig("timezone", `zone=(?P<zone>\w+)`)}},
		{Send: "use {{.zone}}", Mode: terminal.ModeConfig, Sensitive: true},
	}})
	if code(err) != failure.CodeUnsupported || len(res.Steps) != 2 || res.Steps[1].Command != secret.Mask || res.Steps[1].Response.Sent || !s.Healthy() {
		t.Fatalf("err=%v, steps=%d, healthy=%t", err, len(res.Steps), s.Healthy())
	}
}
