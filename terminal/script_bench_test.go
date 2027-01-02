package terminal_test

import (
	"net"
	"strconv"
	"strings"
	"testing"

	"github.com/gatework/net-connector/terminal"
)

func BenchmarkPlaceholders(b *testing.B) {
	for _, n := range []int{1, 32, 1024} {
		b.Run(strconv.Itoa(n), func(b *testing.B) {
			var text strings.Builder
			for i := range n {
				text.WriteString(" {{.port" + strconv.Itoa(i) + "}}")
			}
			line := text.String() + text.String()
			b.ReportAllocs()
			for b.Loop() {
				if got := len(terminal.Placeholders(line)); got != n {
					b.Fatalf("got %d names, want %d", got, n)
				}
			}
		})
	}
}

// BenchmarkScriptCompile isolates validation and binding from device I/O.
func BenchmarkScriptCompile(b *testing.B) {
	for _, tc := range []struct {
		name, send string
	}{
		{"literal", "show interface Ethernet1/1"},
		{"bound", "show interface {{.port}}"},
		{"captured", "show interface {{.port}}"},
	} {
		b.Run(tc.name, func(b *testing.B) {
			sc := terminal.Script{Name: "ports", Vars: map[string]string{"port": "Ethernet1/1"}, Steps: make([]terminal.ScriptStep, 100)}
			for i := range sc.Steps {
				sc.Steps[i].Send = tc.send
			}
			if tc.name == "captured" {
				sc.Steps[0].Capture = []terminal.Signature{terminal.Sig("port", "port=(?P<port>[^ ]+)")}
			}
			b.ReportAllocs()
			for b.Loop() {
				if _, err := sc.Compile(); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

// BenchmarkRunScriptPlan uses a single logged-in session. Disable prompt
// settling to measure the engine without artificial quiet periods.
func BenchmarkRunScriptPlan(b *testing.B) {
	const prompt = "sw1#"
	const query = "show interface Ethernet1/1"
	client, device := net.Pipe()
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer device.Close()
		serveCommands(device, prompt, query, []byte(query+"\r\nEthernet1/1 is up\r\nMTU 1500\r\n"+prompt))
	}()
	b.Cleanup(func() {
		client.Close()
		<-done
	})
	s, err := terminal.New(client, grammar(), creds(), terminal.Options{PromptSettle: -1})
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { s.Close() })
	if err := s.Login(b.Context()); err != nil {
		b.Fatal(err)
	}
	for _, n := range []int{1, 10} {
		b.Run(strconv.Itoa(n), func(b *testing.B) {
			sc := terminal.Script{Name: "ports", Vars: map[string]string{"port": "Ethernet1/1"}, Steps: make([]terminal.ScriptStep, n)}
			for i := range sc.Steps {
				sc.Steps[i].Send = "show interface {{.port}}"
			}
			plan, err := sc.Compile()
			if err != nil {
				b.Fatal(err)
			}
			b.ReportAllocs()
			for b.Loop() {
				res, err := s.RunScriptPlan(b.Context(), plan)
				if err != nil || len(res.Steps) != n || len(res.Steps[n-1].Response.Body) != 2 {
					b.Fatalf("steps=%d err=%v", len(res.Steps), err)
				}
			}
		})
	}
}
