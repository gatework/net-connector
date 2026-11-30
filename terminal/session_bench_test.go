package terminal_test

import (
	"bufio"
	"io"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/gatework/expect/record"
	"github.com/gatework/net-connector/terminal"
	"github.com/gatework/net-connector/vendors/cisco"
)

// BenchmarkRun reads the same response over a logged-in IOS session in 4 KiB
// chunks. Both 1 MiB responses contain identical data after the hostname line.
func BenchmarkRun(b *testing.B) {
	for _, tc := range []struct {
		name      string
		size      int
		earlyHost bool
	}{
		{"64B", 64, false}, {"64KiB", 64 << 10, false}, {"256KiB", 256 << 10, false},
		{"1MiB", 1 << 20, false}, {"1MiBHostEarly", 1 << 20, true},
	} {
		b.Run(tc.name, func(b *testing.B) {
			const query = "show running-config"
			const host = "edge-audit"
			// Equal widths keep chunk boundaries identical in the hostname variants.
			header := "hostname dist-bldg1\r\n"
			if tc.earlyHost {
				header = "hostname " + host + "\r\n"
			}
			const row = "interface Ethernet1/11 description uplink to cabinet 22\r\n"
			body := header + strings.Repeat(row, tc.size/len(row)+1)
			response := []byte(query + "\r\n" + body[:tc.size] + "\r\n" + host + "#")
			client, device := net.Pipe()
			done := make(chan struct{})
			go func() {
				defer close(done)
				defer device.Close()
				serveCommands(device, host+"#", query, response)
			}()
			b.Cleanup(func() {
				client.Close()
				<-done
			})
			s, err := terminal.New(client, cisco.NewIOS().Grammar(), terminal.Credentials{}, terminal.Options{
				Recorder: record.Disabled(), Timeout: 30 * time.Second,
			})
			if err != nil {
				b.Fatal(err)
			}
			b.Cleanup(func() { s.Close() })
			if err := s.Login(b.Context()); err != nil {
				b.Fatal(err)
			}
			b.ReportAllocs()
			b.SetBytes(int64(tc.size))
			for b.Loop() {
				resp, err := s.Run(b.Context(), terminal.Command{Text: query})
				if err != nil || !resp.OK() || len(resp.Body) == 0 {
					b.Fatalf("read failed: %v, %s", err, resp.Verdict)
				}
			}
		})
	}
}

func serveCommands(device net.Conn, prompt, query string, response []byte) {
	if _, err := io.WriteString(device, prompt); err != nil {
		return
	}
	lines := bufio.NewReader(device)
	for {
		line, err := lines.ReadString('\n')
		if err != nil {
			return
		}
		if line != query+"\n" {
			if _, err := io.WriteString(device, strings.TrimSpace(line)+"\r\n"+prompt); err != nil {
				return
			}
			continue
		}
		for offset := 0; offset < len(response); offset += 4096 {
			if _, err := device.Write(response[offset:min(offset+4096, len(response))]); err != nil {
				return
			}
		}
	}
}
