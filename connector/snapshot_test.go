package connector_test

import (
	"slices"
	"testing"
	"time"

	"github.com/gatework/net-connector/connector"
	"github.com/gatework/net-connector/connectortest"
	"github.com/gatework/net-connector/driver"
	"github.com/gatework/net-connector/terminal"
	"github.com/gatework/netops/v2/change"
)

// The clock is an application callback even without policies or observers.
// Change the original slice synchronously at admission, never concurrently.
type admissionClock struct{ next func() }

func (c *admissionClock) now() time.Time {
	if c.next != nil {
		c.next()
		c.next = nil
	}
	return time.Now()
}

func snapshotSession(t *testing.T, platform string, script []step) (*connector.Session, *admissionClock) {
	t.Helper()
	clock := &admissionClock{}
	o := options(t, connectortest.NewDialer(t, slices.Concat(script, bye(t, platform))))
	o.Now = clock.now
	d, err := connector.NewDialer(o)
	if err != nil {
		t.Fatal(err)
	}
	s, err := d.Dial(t.Context(), dev(platform))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if clock.next != nil {
			t.Error("admission callback was not invoked")
		}
		if err := s.Close(); err != nil {
			t.Error(err)
		}
	})
	return s, clock
}

func TestSessionSnapshotsBeforeClock(t *testing.T) {
	t.Parallel()
	const query = "display clock"
	read := append(slices.Clone(h3cLogin), reply(query+"\n", "UTC\r\n<core-1>"))
	t.Run("command", func(t *testing.T) {
		t.Parallel()
		s, clock := snapshotSession(t, "h3c", read)
		cmd := terminal.Command{Text: query, Fail: []terminal.Signature{terminal.Sig("error", "^bad$")}}
		clock.next = func() { cmd.Fail[0].Pattern = "^UTC$" }
		if r, err := s.Run(t.Context(), cmd); err != nil || !r.OK() {
			t.Fatalf("command lost its original failure signatures: %v, %v", r.Reason(), err)
		}
	})
	t.Run("script", func(t *testing.T) {
		t.Parallel()
		s, clock := snapshotSession(t, "h3c", read)
		sc := terminal.Script{Name: "time", Steps: []terminal.ScriptStep{{Send: query}}}
		clock.next = func() { sc.Steps[0].Send = "display version" }
		if _, err := s.RunScript(t.Context(), sc); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("commit", func(t *testing.T) {
		t.Parallel()
		s, clock := snapshotSession(t, "juniper", junos(configureExclusive, reply("run show system commit\n", junosCurrent+junosConfig),
			reply(junosLine+"\n", junosConfig), commitCheck, reply("commit\n", "commit complete"+junosConfig), exitConfig))
		body := []string{junosLine}
		clock.next = func() { body[0] = "set system host-name other" }
		if _, err := s.Commit(t.Context(), body, driver.CommitOptions{}); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("candidate", func(t *testing.T) {
		t.Parallel()
		s, clock := snapshotSession(t, "juniper", junos(configureExclusive, reply(junosLine+"\n", junosConfig), exitConfig))
		c, err := s.Candidate(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		lines := change.Commands(junosLine)
		clock.next = func() { lines[0].Text = "set system host-name other" }
		if _, err := c.Load(t.Context(), lines...); err != nil {
			t.Fatal(err)
		}
		if err := c.Discard(t.Context()); err != nil {
			t.Fatal(err)
		}
	})
}
