package terminal_test

import (
	"bufio"
	"io"
	"net"
	"strconv"
	"strings"
	"testing"

	"github.com/gatework/expect/record"
	"github.com/gatework/net-connector/connectortest"
	"github.com/gatework/net-connector/driver"
	"github.com/gatework/net-connector/terminal"
	"github.com/gatework/net-connector/vendors/juniper"
	"github.com/gatework/netops/failure"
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
			s, err := terminal.New(client, platform.Grammar(), terminal.Credentials{}, terminal.Options{Recorder: record.Disabled()})
			if err != nil {
				b.Fatal(err)
			}
			b.Cleanup(func() { s.Close() })
			if err := s.Login(b.Context()); err != nil {
				b.Fatal(err)
			}
			b.ReportAllocs()
			for b.Loop() {
				rec, err := s.Execute(b.Context(), p)
				if err != nil || rec.Evidence != "commit_ok" {
					b.Fatalf("receipt: %q, %v", rec.Evidence, err)
				}
			}
		})
	}
}
