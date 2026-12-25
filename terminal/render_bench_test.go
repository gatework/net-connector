package terminal

import (
	"strings"
	"testing"
)

// BenchmarkResponse isolates decoding, rendering and classification from
// network scheduling and the quiet interval used to confirm a prompt.
func BenchmarkResponse(b *testing.B) {
	g := Grammar{
		Prompts: []Prompt{{Mode: ModePrivileged, Expr: Host + "#"}},
		Errors:  []Signature{Sig(ReasonInvalidInput, "^% Invalid input")},
		Async:   []string{"^%LINK"},
	}
	c, err := g.compile()
	if err != nil {
		b.Fatal(err)
	}
	s := &Session{c: c, prompt: "sw1#", mode: ModePrivileged}
	cmd := Command{Text: "show running-config"}
	const row = "interface Ethernet1/11 description uplink to cabinet 22\r\n"
	for _, tc := range []struct {
		name, row string
		bytes     int
	}{
		{name: "short", row: row, bytes: 64},
		{name: "plain", row: row, bytes: 1 << 20},
		{name: "color", row: "\x1b[32mactive\x1b[0m\r\n", bytes: 64 << 10},
	} {
		b.Run(tc.name, func(b *testing.B) {
			n := tc.bytes / len(tc.row)
			raw := cmd.Text + "\r\n" + strings.Repeat(tc.row, n)
			b.SetBytes(int64(len(raw)))
			b.ReportAllocs()
			for b.Loop() {
				if r := s.response(cmd, raw, s.prompt); len(r.Body) != n || !r.OK() {
					b.Fatalf("got %d lines, want %d, verdict %s", len(r.Body), n, r.Verdict)
				}
			}
		})
	}
}
