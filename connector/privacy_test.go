package connector_test

import (
	"context"
	"strings"
	"testing"

	"github.com/gatework/net-connector/connector"
	"github.com/gatework/netops/v2/evidence"
)

func TestCollectMasksCredentialsWithoutChangingConfiguration(t *testing.T) {
	t.Parallel()
	const private = "#\r\n sysname core-1\r\n description s3cret en4ble\r\n#\r\nreturn\r\n"
	const cmd = "display current-configuration"
	script := append(append([]step{}, h3cLogin...), reply("display clock\n", "display clock\r\ns3cret en4ble\r\n<core-1>"), reply(cmd+"\n", cmd+"\r\n"+private+"<core-1>"))
	err := open(t, "h3c", script, func(ctx context.Context, s *connector.Session) error {
		c, err := s.Collect(ctx, []string{"display clock"}, nil)
		if err != nil {
			return err
		}
		if raw := c.Outputs[0].Raw; strings.Contains(raw, "s3cret") || strings.Contains(raw, "en4ble") {
			t.Error("query capture contains a session credential")
		}
		config, capture, err := s.ConfigCapture(ctx)
		if err != nil {
			return err
		}
		want := cmd + "\n" + strings.ReplaceAll(private, "\r\n", "\n") + "<core-1>"
		if !strings.Contains(config, "s3cret en4ble") || capture.Outputs[0].Digest() != evidence.DigestString(want) {
			t.Error("configuration recovery bytes or original digest changed")
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}
