package terminal_test

import (
	"bufio"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"

	"github.com/gatework/net-connector/connectortest"
	"github.com/gatework/net-connector/driver"
	"github.com/gatework/net-connector/terminal"
	"github.com/gatework/net-connector/vendors/juniper"
	"github.com/gatework/netops/v2/failure"
	"github.com/gatework/netops/v2/secret"
)

func TestProcedureRequiresNonemptyEvidence(t *testing.T) {
	t.Parallel()
	empty := []terminal.Signature{terminal.Sig("ok", "(?:OK)?")}
	for _, p := range []terminal.Procedure{
		{Name: "overall", Steps: []terminal.Command{{Text: "save"}}, Success: empty},
		{Name: "step", Steps: []terminal.Command{{Text: "save"}}, Evidence: map[int]terminal.StepEvidence{0: {Success: empty}}},
	} {
		t.Run(p.Name, func(t *testing.T) {
			t.Parallel()
			if p.Validate() == nil {
				t.Fatal("empty input could confirm a save")
			}
		})
	}
}

func TestProcedureConsistentLines(t *testing.T) {
	t.Parallel()
	proof := terminal.Signature{Reason: "done", Pattern: "file=(?P<file>cfg|cfg1|s3)(?:cret)?", ConsistentLines: true}
	p := terminal.Procedure{Name: "copy", Steps: []terminal.Command{{Text: "copy"}},
		Success: []terminal.Signature{proof, terminal.Sig("fallback", "complete")}}
	invalid := p
	invalid.Failure = []terminal.Signature{proof}
	if invalid.Validate() == nil {
		t.Fatal("line consistency accepted outside of success evidence")
	}
	plan, err := p.Compile()
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, output string
		confirmed    bool
	}{
		{"whole line", "note file=cfg\r\nfile=cfg1\r\nfile=cfg1", true},
		{"conflict", "file=cfg1\r\nfile=cfg", false},
		{"protected span", "file=s3\r\nfile=s3cret", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			s, _ := session(t, steps(connectortest.Reply("copy\n", tc.output+"\r\ncomplete\r\nsw1#"))...)
			if err := s.Login(t.Context()); err != nil {
				t.Fatal(err)
			}
			rec, err := s.ExecutePlan(t.Context(), plan)
			if tc.confirmed {
				if err != nil || rec.Evidence != "done" || rec.Values["file"] != "cfg1" {
					t.Fatalf("unexpected evidence: %v, err=%v", rec.Evidence, err)
				}
			} else if code(err) != failure.CodeUnconfirmed || rec.Evidence != "" || len(rec.Values) != 0 {
				t.Errorf("ambiguous or protected evidence accepted: %v", err)
			}
		})
	}
}

func TestProcedureRepeatedGroupNames(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, output, want string
		lines              bool
	}{
		{"conflict", "bytes=12/34", "", false},
		{"hidden conflict", "bytes=12/34\r\nbytes=56/34", "", true},
		{"same", "bytes=12/12", "12", true},
		{"alternative", "copied=12", "12", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			s, _ := session(t, steps(connectortest.Reply("copy\n", tc.output+"\r\ncomplete\r\nsw1#"))...)
			if err := s.Login(t.Context()); err != nil {
				t.Fatal(err)
			}
			proof := terminal.Signature{Reason: "done", ConsistentLines: tc.lines,
				Pattern: "bytes=(?P<bytes>[0-9]+)/(?P<bytes>[0-9]+)|copied=(?P<bytes>[0-9]+)"}
			rec, err := s.Execute(t.Context(), terminal.Procedure{Name: "copy", Steps: []terminal.Command{{Text: "copy"}},
				Success: []terminal.Signature{proof, terminal.Sig("fallback", "complete")}})
			if tc.want == "" {
				if code(err) != failure.CodeUnconfirmed || rec.Evidence != "" || len(rec.Values) != 0 {
					t.Errorf("conflicting evidence accepted: %q, %v", rec.Evidence, err)
				}
			} else if err != nil || rec.Evidence != "done" || rec.Values["bytes"] != tc.want {
				t.Errorf("evidence = %q, bytes = %q, error = %v", rec.Evidence, rec.Values["bytes"], err)
			}
		})
	}
}

func TestProcedureEvidenceAcrossResponses(t *testing.T) {
	t.Parallel()
	for _, reject := range []bool{false, true} {
		t.Run("reject="+strconv.FormatBool(reject), func(t *testing.T) {
			t.Parallel()
			s, _ := session(t, steps(
				connectortest.Reply("first\n", "first\r\npart one\r\nsw1#"),
				connectortest.Reply("second\n", "second\r\npart two\r\nsw1#"),
			)...)
			if err := s.Login(t.Context()); err != nil {
				t.Fatal(err)
			}
			sig := terminal.Sig("both", "^part one\n(?P<last>part two)$")
			p := terminal.Procedure{Name: "both", Steps: []terminal.Command{{Text: "first"}, {Text: "second"}}, Success: []terminal.Signature{sig}}
			if reject {
				p.Failure = p.Success
			}
			rec, err := s.Execute(t.Context(), p)
			if reject {
				if failure.Primary(err) != failure.CodeRejected || failure.Reason(err) != "both" {
					t.Fatalf("failure: %v", err)
				}
			} else if err != nil || rec.Evidence != "both" || rec.Values["last"] != "part two" {
				t.Fatalf("receipt: %+v, %v", rec, err)
			}
		})
	}
}

// BenchmarkProcedure measures Junos candidate loading, checking, committing,
// and leaving configuration mode over the same logged-in session.
func BenchmarkProcedure(b *testing.B) {
	for _, n := range []int{10, 100, 1000} {
		b.Run(strconv.Itoa(n), func(b *testing.B) {
			platform := juniper.New()
			body := make([]string, n)
			for i := range body {
				body[i] = "set interfaces lo0 unit " + strconv.Itoa(i) + " description loopback"
			}
			p, err := platform.CommitProcedure(body, driver.CommitOptions{})
			if err != nil {
				b.Fatal(err)
			}
			client, device := net.Pipe()
			done := make(chan struct{})
			go func() {
				defer close(done)
				defer device.Close()
				const op = "\r\nadmin@edge> "
				const config = "\r\n[edit]\r\nadmin@edge# "
				if _, err := io.WriteString(device, op); err != nil {
					return
				}
				r := bufio.NewScanner(device)
				for r.Scan() {
					cmd := r.Text()
					output := config
					switch {
					case strings.HasPrefix(cmd, "set cli "), cmd == "exit configuration-mode":
						output = op
					case cmd == "run show system commit":
						output = "0   2026-01-05 15:00:37 PST by admin via cli" + config
					case cmd == "commit check":
						output = "configuration check succeeds" + config
					case cmd == "commit":
						output = "commit complete" + config
					}
					if _, err := io.WriteString(device, cmd+"\r\n"+output); err != nil {
						return
					}
				}
			}()
			b.Cleanup(func() { client.Close(); <-done })
			s, err := terminal.New(client, platform.Grammar(), terminal.Credentials{}, terminal.Options{PromptSettle: -1})
			if err != nil {
				b.Fatal(err)
			}
			b.Cleanup(func() { s.Close() })
			if err := s.Login(b.Context()); err != nil {
				b.Fatal(err)
			}
			plan, err := p.Compile()
			if err != nil {
				b.Fatal(err)
			}
			for _, compiled := range []bool{false, true} {
				b.Run("compiled="+strconv.FormatBool(compiled), func(b *testing.B) {
					b.ReportAllocs()
					for b.Loop() {
						var rec terminal.Receipt
						var err error
						if compiled {
							rec, err = s.ExecutePlan(b.Context(), plan)
						} else {
							rec, err = s.Execute(b.Context(), p)
						}
						if err != nil || rec.Evidence != "commit_ok" {
							b.Fatalf("receipt: %q, %v", rec.Evidence, err)
						}
					}
				})
			}
		})
	}
}

func TestProcedurePlanIndependentRuns(t *testing.T) {
	t.Parallel()
	p := terminal.Procedure{
		Name: "upload",
		Steps: []terminal.Command{
			{Text: "locate", Capture: []terminal.Signature{terminal.Sig("named", "file=(?P<file>.+)")}},
			{Text: "copy {file}", Rules: []terminal.Rule{{Name: "confirm", Pattern: "Copy now[?]", Reply: terminal.Answer("yes")}}},
		},
		Evidence: map[int]terminal.StepEvidence{
			1: {Success: []terminal.Signature{terminal.Sig("sent", "done bytes=(?P<bytes>[0-9]+)")}},
		},
	}
	plan, err := p.Compile()
	if err != nil {
		t.Fatal(err)
	}
	// Mutate all caller-owned slices as well as the preview before dispatch.
	p.Steps[0].Capture[0] = terminal.Sig("other", "never")
	p.Steps[1].Rules[0].Reply = terminal.Answer("no")
	p.Steps[1].Text = "wrong"
	p.Evidence[1].Success[0] = terminal.Sig("wrong", "never")
	delete(p.Evidence, 1)
	checks := plan.Checks()
	if len(checks) != 2 || checks[1].Step != 2 || checks[1].Text != "copy {file}" {
		t.Fatal(checks)
	}
	checks[1].Text = "other"
	if plan.Checks()[1].Text != "copy {file}" {
		t.Fatal("preview aliased the plan")
	}
	for _, id := range []string{"11", "22", "33"} {
		t.Run(id, func(t *testing.T) {
			t.Parallel()
			// Share the immutable plan across parallel runs. Only each
			// simulated session and its deadlines belong to its own clock.
			synctest.Test(t, func(t *testing.T) {
				file := "core" + id
				s, _ := session(t, steps(
					connectortest.Reply("locate\n", "file="+file+"\r\nsw1#"),
					connectortest.Reply("copy "+file+"\n", "Copy now?"),
					connectortest.Reply("yes\n", "\r\ndone bytes="+id+"\r\nsw1#"),
				)...)
				if err := s.ValidateProcedurePlan(plan); err != nil {
					t.Fatal(err)
				}
				if err := s.Login(t.Context()); err != nil {
					t.Fatal(err)
				}
				rec, err := s.ExecutePlan(t.Context(), plan)
				if err != nil || rec.Evidence != "sent" || rec.Values["file"] != file || rec.Values["bytes"] != id || rec.SentAt != rec.Responses[1].Started {
					t.Fatalf("receipt = %+v, %v", rec, err)
				}
				clear(rec.Values)
			})
		})
	}
}

func TestProcedurePlanValidationAndPrivacy(t *testing.T) {
	t.Parallel()
	s, _ := session(t, steps(connectortest.Reply("show\n", "done\r\nsw1#"))...)
	if err := s.Login(t.Context()); err != nil {
		t.Fatal(err)
	}
	const private = "masked-step-fixture"
	p := terminal.Procedure{
		Name: "probe", Steps: []terminal.Command{{Text: private, Sensitive: true}, {Text: "next", Mode: "unknown"}},
		Success: []terminal.Signature{terminal.Sig("done", "done")},
	}
	plan, err := p.Compile()
	if err != nil {
		t.Fatal(err)
	}
	if plan.Checks()[0].Text != secret.Mask || strings.Contains(fmt.Sprintf("%v %#v", plan, plan), private) {
		t.Fatal("plan exposed sensitive command")
	}
	for _, tc := range []struct {
		plan terminal.ProcedurePlan
		want failure.Code
	}{
		{terminal.ProcedurePlan{}, failure.CodeInvalid},
		{plan, failure.CodeUnsupported},
	} {
		if err := s.ValidateProcedurePlan(tc.plan); code(err) != tc.want {
			t.Fatal(err)
		}
		if rec, err := s.ExecutePlan(t.Context(), tc.plan); code(err) != tc.want || len(rec.Responses) != 0 {
			t.Fatal(err)
		}
	}
	if r, err := s.Run(t.Context(), terminal.Command{Text: "show"}); err != nil || !r.OK() {
		t.Fatal(err)
	}
}

func TestProcedurePlanEmptyEvidenceMapIsDetached(t *testing.T) {
	t.Parallel()
	synctest.Test(t, testProcedurePlanEmptyEvidenceMapIsDetached)
}

func testProcedurePlanEmptyEvidenceMapIsDetached(t *testing.T) {
	p := terminal.Procedure{Name: "read", Steps: []terminal.Command{{Text: "show"}}, Evidence: map[int]terminal.StepEvidence{},
		Success: []terminal.Signature{terminal.Sig("done", "s3cret file=(?P<name>.+)")}}
	plan, err := p.Compile()
	if err != nil {
		t.Fatal(err)
	}
	p.Evidence[0] = terminal.StepEvidence{Failure: []terminal.Signature{terminal.Sig("late", "file")}}
	s, _ := session(t, steps(connectortest.Reply("show\n", "s3cret file=core.cfg\r\nsw1#"))...)
	if err := s.Login(t.Context()); err != nil {
		t.Fatal(err)
	}
	rec, err := s.ExecutePlan(t.Context(), plan)
	if err != nil || rec.Evidence != "done" || rec.Values["name"] != "core.cfg" || rec.Responses[0].Text() != secret.Mask+" file=core.cfg" {
		t.Fatalf("unrelated capture lost or late mutation applied: %v", err)
	}
}
