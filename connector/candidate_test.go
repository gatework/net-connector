package connector_test

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/gatework/net-connector/connector"
	"github.com/gatework/net-connector/connectortest"
	"github.com/gatework/net-connector/driver"
	"github.com/gatework/net-connector/terminal"
	"github.com/gatework/netops/change"
	"github.com/gatework/netops/device"
	"github.com/gatework/netops/failure"
)

var junosLogin = []step{
	send("--- JUNOS 21.4R3 built 2026-01-01\r\nadmin@mx1> "),
	reply("set cli screen-length 0\n", "set cli screen-length 0\r\nScreen length set to 0\r\n\r\nadmin@mx1> "),
	reply("set cli screen-width 0\n", "set cli screen-width 0\r\nScreen width set to 0\r\n\r\nadmin@mx1> "),
}

func junos(more ...step) []step { return append(append([]step{}, junosLogin...), more...) }

var (
	configureExclusive = reply("configure exclusive\n", "configure exclusive\r\nwarning: uncommitted changes will be discarded on exit\r\nEntering configuration mode\r\n\r\n[edit]\r\nadmin@mx1# ")
	commitCheck        = reply("commit check\n", "commit check\r\nconfiguration check succeeds\r\n\r\n[edit]\r\nadmin@mx1# ")
	exitConfig         = reply("exit configuration-mode\n", "exit configuration-mode\r\nExiting configuration mode\r\n\r\nadmin@mx1> ")
	commitConfirmed5   = reply("commit confirmed 5\n", "commit confirmed 5\r\ncommit confirmed will be automatically rolled back in 5 minutes unless confirmed\r\ncommit complete\r\n\r\n# commit confirmed will be rolled back in 5 minutes\r\n[edit]\r\nadmin@mx1# ")
)

// "commit confirmed" is no longer confirmed by the same procedure: the
// commit stays pending until ConfirmCommit, sent separately.
func TestJunosCommitConfirmedStaysPending(t *testing.T) {
	t.Parallel()
	script := junos(
		configureExclusive, reply("run show system commit\n", junosCurrent+junosConfig),
		reply("set interfaces ge-0/0/1 disable\n", "set interfaces ge-0/0/1 disable\r\n\r\n[edit]\r\nadmin@mx1# "),
		commitCheck, commitConfirmed5, exitConfig,
		configureExclusive, reply("run show system commit\n", junosCurrent+" commit confirmed, rollback in 5mins"+junosConfig), commitCheck, exitConfig,
	)
	err := open(t, "juniper", script, func(ctx context.Context, s *connector.Session) error {
		before := time.Now()
		rec, err := s.Commit(ctx, []string{"set interfaces ge-0/0/1 disable"}, driver.CommitOptions{Confirm: 5})
		if err != nil {
			return err
		}
		deadline, pending := s.PendingCommit()
		if rec.Evidence != "commit_pending" || rec.Values["minutes"] != "5" || !pending || deadline.Before(before.Add(5*time.Minute)) {
			t.Errorf("commit: %+v pending=%v deadline=%v", rec, pending, deadline)
		}
		if rec, err = s.ConfirmCommit(ctx); err != nil || rec.Evidence != "commit_ok" {
			t.Errorf("confirm: %+v %v", rec, err)
		}
		if _, pending := s.PendingCommit(); pending {
			t.Error("still pending after confirm")
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestCandidateLoadCommit(t *testing.T) {
	t.Parallel()
	j := &journal{}
	script := junos(
		configureExclusive,
		reply("set system host-name mx1\n", "set system host-name mx1\r\n\r\n[edit]\r\nadmin@mx1# "),
		reply("set system ntp server 192.0.2.1\n", "set system ntp server 192.0.2.1\r\n\r\n[edit]\r\nadmin@mx1# "),
		reply("run show system commit\n", junosCurrent+junosConfig), commitCheck, commitConfirmed5, exitConfig,
		connectortest.Hangup("exit\n"),
	)
	d := hooked(t, script, j.hooks("audit"))
	opErr, closeErr := d.Open(t.Context(), dev("juniper"), func(ctx context.Context, s *connector.Session) error {
		c, err := s.Candidate(ctx)
		if err != nil {
			return err
		}
		defer func() { _ = c.Close(ctx) }() // a committed candidate closes without sending anything
		if _, err := c.Load(ctx, change.Commands("set system host-name mx1", "set system ntp server 192.0.2.1")...); err != nil {
			return err
		}
		cm, err := c.Commit(ctx, driver.CommitOptions{Confirm: 5})
		if err == nil && !cm.Pending() {
			t.Errorf("commit = %+v", cm)
		}
		if _, err := c.Load(ctx, change.Commands("set x")...); failure.Reason(err) != "candidate_closed" {
			t.Errorf("load after commit: %v", err)
		}
		return err
	})
	if opErr != nil || closeErr != nil {
		t.Fatal(opErr, closeErr)
	}
	for _, want := range []string{"audit:after:candidate_open::", "audit:after:candidate_load::", "audit:after:candidate_commit::"} {
		if !contains(j.get(), want) {
			t.Errorf("missing %s in %v", want, j.get())
		}
	}
}

func TestJunosCommitEvidenceAtDisconnect(t *testing.T) {
	t.Parallel()
	const line = "set system host-name mx1"
	for _, tt := range []struct {
		name     string
		staged   bool
		accepted bool
	}{
		{"apply disconnected during exit", false, true},
		{"candidate disconnected during exit", true, true},
		{"commit check alone", false, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			load := reply(line+"\n", junosConfig)
			checkPending := reply("run show system commit\n", junosCurrent+junosConfig)
			script := junos(configureExclusive)
			if tt.staged {
				script = append(script, load, checkPending)
			} else {
				script = append(script, checkPending, load)
			}
			script = append(script, commitCheck)
			if tt.accepted {
				ack := reply(commitConfirmed5.Want, strings.ReplaceAll(commitConfirmed5.Send, "5 minutes", "3 minutes"))
				script = append(script, ack, connectortest.Hangup("exit configuration-mode\n"))
			} else {
				script = append(script, connectortest.Hangup(commitConfirmed5.Want))
			}
			sentAt := time.Date(2026, 12, 2, 1, 2, 3, 0, time.UTC)
			now := sentAt.Add(-time.Hour)
			o := options(t, connectortest.NewDialer(t, script))
			o.Now = func() time.Time { return now }
			o.Hooks = []connector.Hooks{{BeforeCommand: func(_ context.Context, _ device.Device, cmd connector.CommandInfo) error {
				switch cmd.Text {
				case "commit confirmed 5":
					now = sentAt
				case "exit configuration-mode":
					now = sentAt.Add(2 * time.Minute)
				}
				return nil
			}}}
			d, err := connector.NewDialer(o)
			if err != nil {
				t.Fatal(err)
			}
			opErr, closeErr := d.Open(t.Context(), dev("juniper"), func(ctx context.Context, s *connector.Session) error {
				opts := driver.CommitOptions{Confirm: 5}
				var rec terminal.Receipt
				var deadline time.Time
				if tt.staged {
					c, err := s.Candidate(ctx)
					if err != nil {
						return err
					}
					if _, err := c.Load(ctx, change.Commands(line)...); err != nil {
						return err
					}
					cm, err := c.Commit(ctx, opts)
					rec, deadline = cm.Receipt, cm.Deadline
					if code(err) != failure.CodeClosed {
						t.Fatalf("candidate commit error = %v", err)
					}
				} else {
					rep, err := s.Apply(ctx, connector.ConfigSet{Lines: change.Commands(line), Commit: opts})
					if code(err) != failure.CodeClosed || rep.Commit == nil || rep.Saved != tt.accepted {
						t.Fatalf("apply = %+v, %v", rep, err)
					}
					rec, deadline = *rep.Commit, rep.Deadline
				}
				pending, ok := s.PendingCommit()
				if ok != tt.accepted || !deadline.Equal(rec.Deadline) || !pending.Equal(deadline) {
					t.Fatalf("pending=%t session=%v returned=%v receipt=%v", ok, pending, deadline, rec.Deadline)
				}
				last := rec.Responses[len(rec.Responses)-1]
				if last.Verdict != terminal.Unanswered || !last.Sent || last.Written != len(last.Command+"\n") {
					t.Errorf("last command = %+v", last)
				}
				if tt.accepted {
					if rec.Evidence != "commit_pending" || rec.Values["minutes"] != "3" || !rec.SentAt.Equal(sentAt) ||
						!rec.AcknowledgedAt.Equal(sentAt) || !deadline.Equal(sentAt.Add(3*time.Minute)) {
						t.Errorf("proof = %q values=%v sent=%v acknowledged=%v deadline=%v", rec.Evidence, rec.Values, rec.SentAt, rec.AcknowledgedAt, deadline)
					}
				} else if rec.Evidence != "" || !rec.SentAt.IsZero() || !deadline.IsZero() {
					t.Errorf("premature commit evidence = %+v", rec)
				}
				return nil
			})
			if opErr != nil || closeErr != nil {
				t.Fatal(opErr, closeErr)
			}
		})
	}
}

// A rejected line keeps the candidate open; closing it discards the
// change through the grammar's discard_uncommitted answer.
func TestCandidateRejectedLineDiscards(t *testing.T) {
	t.Parallel()
	script := junos(
		configureExclusive,
		reply("set system host-name mx1\n", "set system host-name mx1\r\n\r\n[edit]\r\nadmin@mx1# "),
		reply("set bogus ntp\n", "set bogus ntp\r\n    ^\r\nsyntax error.\r\n\r\n[edit]\r\nadmin@mx1# "),
		reply("exit configuration-mode\n", "exit configuration-mode\r\nThe configuration has been changed but not committed\r\nExit with uncommitted changes? [yes,no] (yes) "),
		reply("yes\n", "yes\r\nExiting configuration mode\r\n\r\nadmin@mx1> "),
		connectortest.Hangup("exit\n"),
	)
	d := hooked(t, script)
	opErr, closeErr := d.Open(t.Context(), dev("juniper"), func(ctx context.Context, s *connector.Session) error {
		c, err := s.Candidate(ctx)
		if err != nil {
			return err
		}
		res, err := c.Load(ctx, change.Commands("set system host-name mx1", "set bogus ntp", "never sent")...)
		if code(err) != failure.CodeRejected || len(res) != 2 {
			t.Errorf("load: %+v %v", res, err)
		}
		return c.Close(ctx)
	})
	if opErr != nil || closeErr != nil {
		t.Fatal(opErr, closeErr)
	}
}

func TestCandidateUnsupported(t *testing.T) {
	t.Parallel()
	err := open(t, "h3c", h3cLogin, func(ctx context.Context, s *connector.Session) error {
		_, err := s.Candidate(ctx)
		return err
	})
	if code(err) != failure.CodeUnsupported {
		t.Fatalf("err = %v", err)
	}
}

func contains(list []string, s string) bool { return slices.Contains(list, s) }
