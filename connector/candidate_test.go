package connector_test

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/gatework/net-connector/connector"
	"github.com/gatework/net-connector/connectortest"
	"github.com/gatework/net-connector/driver"
	"github.com/gatework/net-connector/terminal"
	"github.com/gatework/netops/v2/change"
	"github.com/gatework/netops/v2/failure"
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
	commitConfirmed5   = reply("commit confirmed 5\n", "commit confirmed 5\r\ncommit confirmed will be automatically rolled back in 5 minutes unless confirmed\r\ncommit complete revision R42\r\n\r\n# commit confirmed will be rolled back in 5 minutes\r\n[edit]\r\nadmin@mx1# ")
)

func TestJunosRequiresUniqueRevisionForWindow(t *testing.T) {
	t.Parallel()
	err := open(t, "juniper", junos(configureExclusive, exitConfig), func(ctx context.Context, s *connector.Session) error {
		opts := driver.CommitOptions{Confirm: 5}
		if _, err := s.Commit(ctx, []string{junosLine}, opts); code(err) != failure.CodeUnsupported {
			t.Fatalf("commit: %v", err)
		}
		set := connector.ConfigSet{Lines: change.Commands(junosLine), Commit: opts}
		if err := s.PreflightApply(ctx, set); code(err) != failure.CodeUnsupported {
			t.Fatalf("preflight: %v", err)
		}
		if _, err := s.Apply(ctx, set); code(err) != failure.CodeUnsupported {
			t.Fatalf("apply: %v", err)
		}
		if _, err := s.ConfirmCommit(ctx, connector.CommitProof{}); code(err) != failure.CodeUnsupported {
			t.Fatalf("confirm: %v", err)
		}
		c, err := s.Candidate(ctx)
		if err != nil {
			return err
		}
		if _, err := c.Commit(ctx, opts); code(err) != failure.CodeUnsupported {
			t.Fatalf("candidate: %v", err)
		}
		return c.Discard(ctx)
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestCandidate_LoadValidatesWholeBatch(t *testing.T) {
	t.Parallel()
	const valid = "set system host-name mx1"
	script := junos(configureExclusive, reply(valid+"\n", junosConfig), exitConfig)
	err := open(t, "juniper", script, func(ctx context.Context, s *connector.Session) error {
		c, err := s.Candidate(ctx)
		if err != nil {
			return err
		}
		lines, err := c.Load(ctx, change.Commands("set system host-name other", "invalid\nline")...)
		if code(err) != failure.CodeInvalid || len(lines) != 0 || !s.Healthy() {
			t.Fatalf("invalid load returned %v, %v", lines, err)
		}
		if _, err := c.Load(ctx, change.Commands(valid, "commit check")...); failure.Reason(err) != "candidate_edit" {
			t.Fatalf("control step in candidate: %v", err)
		}
		// The candidate is still owned by c and accepts a corrected batch.
		lines, err = c.Load(ctx, change.Commands(valid)...)
		if err != nil || len(lines) != 1 || lines[0].Command != valid || !lines[0].Sent {
			t.Fatalf("corrected load returned %v, %v", lines, err)
		}
		return c.Discard(ctx)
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
		reply("run show system commit\n", junosCurrent+junosConfig), commitCheck, reply("commit\n", "commit complete"+junosConfig), exitConfig,
		connectortest.Hangup("exit\n"),
	)
	d := hooked(t, script, j.observe)
	opErr, closeErr := d.Open(t.Context(), dev("juniper"), func(ctx context.Context, s *connector.Session) error {
		c, err := s.Candidate(ctx)
		if err != nil {
			return err
		}
		defer func() { _ = c.Close(ctx) }() // a committed candidate closes without sending anything
		if _, err := c.Load(ctx, change.Commands("set system host-name mx1", "set system ntp server 192.0.2.1")...); err != nil {
			return err
		}
		cm, err := c.Commit(ctx, driver.CommitOptions{})
		if err == nil && (cm.Pending() || cm.Receipt.Evidence != "commit_ok") {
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

func TestCandidateOwnsSessionUntilFinished(t *testing.T) {
	t.Parallel()
	d := dialer(t, junos(
		configureExclusive, exitConfig,
		configureExclusive, exitConfig,
		connectortest.Hangup("exit\n"),
	))
	opErr, closeErr := d.Open(t.Context(), dev("juniper"), func(ctx context.Context, s *connector.Session) error {
		first, err := s.Candidate(ctx)
		if err != nil {
			return err
		}
		if _, err := s.Candidate(ctx); code(err) != failure.CodeBusy || failure.Reason(err) != "candidate_open" {
			t.Fatalf("second candidate while first is open: %v", err)
		}
		if _, err := s.Show(ctx, "show version"); code(err) != failure.CodeBusy {
			t.Fatalf("session command while candidate is open: %v", err)
		}
		if _, err := s.Commit(ctx, []string{"set system host-name mx1"}, driver.CommitOptions{}); code(err) != failure.CodeBusy {
			t.Fatalf("session commit while candidate is open: %v", err)
		}
		if err := first.Discard(ctx); err != nil {
			return err
		}
		second, err := s.Candidate(ctx)
		if err != nil {
			return err
		}
		if err := first.Close(ctx); err != nil {
			return err
		}
		if _, err := first.Load(ctx, change.Commands("set system host-name mx1")...); failure.Reason(err) != "candidate_closed" {
			t.Fatalf("old candidate used the new candidate's session: %v", err)
		}
		// Closing the session itself must still leave an open candidate
		// and log out. The old handle cannot discard again afterwards.
		if err := s.CloseContext(ctx); err != nil {
			return err
		}
		return second.Close(ctx)
	})
	if opErr != nil || closeErr != nil {
		t.Fatal(opErr, closeErr)
	}
}

func TestCandidateVetoKeepsCandidateOpen(t *testing.T) {
	t.Parallel()
	var denyDiscard = true
	d := hooked(t, junos(configureExclusive, exitConfig, connectortest.Hangup("exit\n")), nil, func(_ context.Context, c connector.Check) error {
		if c.Op == connector.OpCandidateDiscard && denyDiscard || c.Op == connector.OpCandidateCommit && c.Phase == connector.CheckSend {
			return errPolicy
		}
		return nil
	})
	opErr, closeErr := d.Open(t.Context(), dev("juniper"), func(ctx context.Context, s *connector.Session) error {
		c, err := s.Candidate(ctx)
		if err != nil {
			return err
		}
		if _, err := c.Commit(ctx, driver.CommitOptions{}); !errors.Is(err, errPolicy) {
			t.Fatalf("candidate commit veto: %v", err)
		}
		if err := c.Discard(ctx); !errors.Is(err, errPolicy) {
			t.Fatalf("candidate discard veto: %v", err)
		}
		if !s.Healthy() || !strings.HasSuffix(strings.TrimSpace(s.Prompt()), "#") {
			t.Fatal("veto changed the session state")
		}
		denyDiscard = false
		return c.Discard(ctx)
	})
	if opErr != nil || closeErr != nil {
		t.Fatal(opErr, closeErr)
	}
}

func TestCandidate_ClosingSessionRefusesChanges(t *testing.T) {
	t.Parallel()
	var candidate *connector.Candidate
	script := junos(configureExclusive, exitConfig, connectortest.Hangup("exit\n"))
	d := hooked(t, script, nil)
	opErr, closeErr := d.Open(t.Context(), dev("juniper"), func(ctx context.Context, s *connector.Session) error {
		var err error
		candidate, err = s.Candidate(ctx)
		if err != nil {
			return err
		}
		if err := s.CloseContext(ctx); err != nil {
			return err
		}
		if s.Healthy() {
			t.Fatal("closing session is still available")
		}
		if _, err := candidate.Load(ctx, change.Commands(junosLine)...); code(err) != failure.CodeClosed {
			t.Errorf("load after close = %v", err)
		}
		if _, err := candidate.Commit(ctx, driver.CommitOptions{}); code(err) != failure.CodeClosed {
			t.Errorf("commit after close = %v", err)
		}
		return candidate.Discard(ctx)
	})
	if opErr != nil || closeErr != nil {
		t.Fatal(opErr, closeErr)
	}
}

func TestSession_CloseCancelsUnsentCommit(t *testing.T) {
	t.Parallel()
	started := make(chan struct{})
	policy := func(ctx context.Context, c connector.Check) error {
		if c.Op == connector.OpCommit && c.Phase == connector.CheckOperation {
			close(started)
			<-ctx.Done()
		}
		return nil
	}
	d := hooked(t, junos(connectortest.Hangup("exit\n")), nil, policy)
	s, err := d.Dial(t.Context(), dev("juniper"))
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := s.Commit(t.Context(), []string{junosLine}, driver.CommitOptions{})
		done <- err
	}()
	select {
	case <-started:
	case err := <-done:
		t.Fatalf("commit ended early: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if err := <-done; code(err) != failure.CodeClosed {
		t.Errorf("commit: %v", err)
	}
	if _, pending := s.PendingCommit(); pending {
		t.Fatal("unsent commit has a deadline")
	}
}

func TestRevisionCommitEvidenceAtDisconnect(t *testing.T) {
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
			o := revisionOptions(t, script)
			o.Now = func() time.Time { return now }
			o.Policies = []connector.Policy{func(_ context.Context, cmd connector.Check) error {
				if cmd.Phase != connector.CheckSend {
					return nil
				}
				switch cmd.Text {
				case "commit confirmed 5":
					now = sentAt
				case "exit configuration-mode":
					now = sentAt.Add(2 * time.Minute)
				}
				return nil
			}}
			d, err := connector.NewDialer(o)
			if err != nil {
				t.Fatal(err)
			}
			opErr, closeErr := d.Open(t.Context(), revisionDevice(), func(ctx context.Context, s *connector.Session) error {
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
	d := hooked(t, script, nil)
	opErr, closeErr := d.Open(t.Context(), dev("juniper"), func(ctx context.Context, s *connector.Session) error {
		c, err := s.Candidate(ctx)
		if err != nil {
			return err
		}
		res, err := c.Load(ctx, change.Commands("set system host-name mx1", "set bogus ntp", "set never sent")...)
		if code(err) != failure.CodeRejected || len(res) != 2 {
			t.Errorf("load: %+v %v", res, err)
		}
		if _, e := c.Commit(ctx, driver.CommitOptions{}); failure.Reason(e) != "candidate_discard_only" {
			t.Fatalf("commit after rejection: %v", e)
		}
		if _, e := c.Load(ctx, change.Commands(junosLine)...); failure.Reason(e) != "candidate_discard_only" {
			t.Fatalf("load after rejection: %v", e)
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
