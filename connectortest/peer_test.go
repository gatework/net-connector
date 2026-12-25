package connectortest

import (
	"bytes"
	"io"
	"net"
	"strings"
	"testing"

	"github.com/gatework/expect"
)

func TestDevice_ErrorHidesWireData(t *testing.T) {
	t.Parallel()
	const marker = "sensitive-example"
	for _, tt := range []struct {
		name   string
		script []Step
		input  string
	}{
		{name: "mismatch", script: []Step{Reply(marker+"a", "")}, input: marker + "b"},
		{name: "early EOF", script: []Step{Reply(marker+"a", "")}, input: marker},
		{name: "masked EOF", script: []Step{{Want: expect.Mask + "\n", Masked: true}}, input: marker},
		{name: "unexpected input", input: marker},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			// Exercise the mismatch path without registering a failing
			// automatic assertion on the test that verifies the diagnostic.
			client, server := net.Pipe()
			d := &Device{conn: server, done: make(chan struct{}), total: len(tt.script), stream: &bytes.Buffer{}}
			go d.serve(tt.script)
			_, _ = io.WriteString(client, tt.input)
			_ = client.Close()
			<-d.done
			if err := d.Err(); err == nil || strings.Contains(err.Error(), marker) {
				t.Fatal("missing mismatch or diagnostic exposed input")
			}
		})
	}
}
