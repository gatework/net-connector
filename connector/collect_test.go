package connector_test

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/gatework/net-connector/connector"
	"github.com/gatework/net-connector/connectortest"
)

// An application callback may reuse its input slice. Execute the validated
// sequence even without a policy or event observer, including repeated reads.
func TestCollectKeepsReviewedCommands(t *testing.T) {
	t.Parallel()
	const cmd = "display clock"
	script := append(slices.Clone(h3cLogin),
		reply(cmd+"\n", cmd+"\r\n10:00\r\n<core-1>"),
		reply(cmd+"\n", cmd+"\r\n10:01\r\n<core-1>"),
		connectortest.Hangup("quit\n"))
	commands := []string{cmd, cmd}
	o := options(t, connectortest.NewDialer(t, script))
	calls := -1
	o.Now = func() time.Time {
		if calls >= 0 {
			calls++
			if calls == 2 {
				commands[1] = "display version"
			}
		}
		return time.Now()
	}
	d, err := connector.NewDialer(o)
	if err != nil {
		t.Fatal(err)
	}
	op, closed := d.Open(t.Context(), dev("h3c"), func(ctx context.Context, s *connector.Session) error {
		calls = 0
		c, err := s.Collect(ctx, commands, nil)
		if commands[1] == cmd || len(c.Outputs) != 2 || c.Outputs[0].Command != cmd || c.Outputs[1].Command != cmd ||
			!strings.Contains(c.Outputs[0].Raw, "10:00") || !strings.Contains(c.Outputs[1].Raw, "10:01") {
			t.Error("reviewed order or distinct observations lost")
		}
		return err
	})
	if op != nil || closed != nil {
		t.Fatal(op, closed)
	}
}
