package connector_test

import (
	"context"
	"testing"

	"github.com/gatework/net-connector/connector"
	"github.com/gatework/net-connector/driver"
	"github.com/gatework/netops/failure"
)

const (
	junosOp      = "\r\nadmin@mx1> "
	junosConfig  = "\r\n[edit]\r\nadmin@mx1# "
	junosCurrent = "0   2026-01-05 15:00:37 PST by admin via cli"
	junosLine    = "set system host-name mx1"
)

func junosScript(more ...step) []step {
	return append([]step{
		send(junosOp),
		reply("set cli screen-length 0\n", junosOp),
		reply("set cli screen-width 0\n", junosOp),
	}, more...)
}

func TestJunosConfirmedCommitStaysPending(t *testing.T) {
	t.Parallel()
	script := junosScript(
		reply("configure exclusive\n", "Entering configuration mode"+junosConfig),
		reply("run show system commit\n", junosCurrent+junosConfig),
		reply(junosLine+"\n", junosConfig),
		reply("commit check\n", "configuration check succeeds"+junosConfig),
		reply("commit confirmed 5 comment \"maintenance\"\n", "commit confirmed will be automatically rolled back in 5 minutes unless confirmed\r\ncommit complete"+junosConfig),
		reply("exit configuration-mode\n", junosOp),
	)
	err := open(t, "juniper", script, func(ctx context.Context, s *connector.Session) error {
		rec, err := s.Commit(ctx, []string{junosLine}, driver.CommitOptions{Confirm: 5, Comment: "maintenance"})
		if err == nil && (rec.Evidence != "commit_pending" || rec.Values["minutes"] != "5") {
			t.Errorf("pending receipt = %s %v", rec.Evidence, rec.Values)
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestJunosCommitPreflight(t *testing.T) {
	t.Parallel()
	const pending = " commit confirmed, rollback in 3mins"
	for _, tc := range []struct {
		name, history string
		want          failure.Code
	}{
		{"pending", junosCurrent + pending, failure.CodeRejected},
		{"unknown", "unavailable", failure.CodeUnconfirmed},
		{"unknown_state", junosCurrent + " (unknown state)", failure.CodeUnconfirmed},
		{"history_only", junosCurrent + "\r\n1   2025-01-05 15:00:37 PST by admin via cli" + pending, failure.CodeUnset},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			script := junosScript(reply("configure exclusive\n", junosConfig),
				reply("run show system commit\n", tc.history+junosConfig))
			if tc.want == failure.CodeUnset {
				script = append(script, reply(junosLine+"\n", junosConfig), reply("commit check\n", "configuration check succeeds"+junosConfig), reply("commit\n", "commit complete"+junosConfig))
			}
			script = append(script, reply("exit configuration-mode\n", junosOp))
			err := open(t, "juniper", script, func(ctx context.Context, s *connector.Session) error {
				_, err := s.Commit(ctx, []string{junosLine}, driver.CommitOptions{})
				return err
			})
			if code(err) != tc.want || tc.want == failure.CodeRejected && failure.Reason(err) != "commit_already_pending" {
				t.Fatalf("history preflight = %v, want %v", err, tc.want)
			}
		})
	}
}

func TestJunosCommitNeedsEvidenceFromEachCriticalStep(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name      string
		check     string
		runCommit bool
	}{
		{"silent_check", "", false},
		{"silent_commit", "configuration check succeeds\r\ncommit complete", true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			script := junosScript(
				reply("configure exclusive\n", "Entering configuration mode"+junosConfig),
				reply("run show system commit\n", junosCurrent+junosConfig),
				reply(junosLine+"\n", "commit complete"+junosConfig),
				reply("commit check\n", tt.check+junosConfig),
			)
			if tt.runCommit {
				script = append(script, reply("commit\n", junosConfig))
			}
			script = append(script, reply("exit configuration-mode\n", junosOp))
			err := open(t, "juniper", script, func(ctx context.Context, s *connector.Session) error {
				_, err := s.Commit(ctx, []string{junosLine}, driver.CommitOptions{})
				return err
			})
			if code(err) != failure.CodeUnconfirmed {
				t.Fatalf("missing evidence: %v", err)
			}
		})
	}
}

func TestPANOSCommitEvidence(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name, result string
		want         failure.Code
	}{
		{"success", "Configuration committed successfully", failure.CodeUnset},
		{"rejected", "Validation Error: Invalid object", failure.CodeRejected},
		{"silent", "", failure.CodeUnconfirmed},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			const op = "\r\nadmin@fw(active)> "
			const config = "\r\n[edit]\r\nadmin@fw(active)# "
			script := []step{
				send(op), reply("set cli pager off\n", op),
				reply("configure\n", "Entering configuration mode"+config),
				reply("set deviceconfig system hostname fw\n", "Configuration committed successfully"+config),
				reply("commit\n", tt.result+config), reply("exit\n", op),
			}
			err := open(t, "palo_alto", script, func(ctx context.Context, s *connector.Session) error {
				rec, err := s.Commit(ctx, []string{"set deviceconfig system hostname fw"}, driver.CommitOptions{})
				if err == nil && rec.Evidence != "commit_ok" {
					t.Errorf("evidence = %q", rec.Evidence)
				}
				return err
			})
			if code(err) != tt.want {
				t.Fatalf("got %v, want %v", err, tt.want)
			}
		})
	}
}

func TestCentecSaveEvidence(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name, result string
		want         failure.Code
	}{
		{"success", "Note: if no space left is reported, free storage.\r\n[OK]", failure.CodeUnset},
		{"rejected", "% Error: no space left", failure.CodeRejected},
		{"silent", "", failure.CodeUnconfirmed},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			const prompt = "\r\ncore# "
			script := []step{send(prompt), reply("terminal length 0\n", prompt),
				reply("copy running-config startup-config\n", tt.result+prompt)}
			err := open(t, "centec", script, func(ctx context.Context, s *connector.Session) error { return s.Save(ctx) })
			if code(err) != tt.want {
				t.Fatalf("got %v, want %v", err, tt.want)
			}
		})
	}
}

func TestComwareAndVRPErrorLines(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct{ platform, prepare string }{{"h3c", "screen-length disable"}, {"huawei", "screen-length 0 temporary"}} {
		t.Run(tt.platform, func(t *testing.T) {
			t.Parallel()
			const prompt = "\r\n<sw1>"
			const command = "display current-configuration"
			const description = " description Spare for module not found during inventory"
			script := []step{
				send(prompt), reply(tt.prepare+"\n", prompt),
				reply(command+"\n", command+"\r\n"+description+"\r\n description system is busy"+prompt),
				reply("display interface GE0/0/99\n", "Error: The interface does not exist."+prompt),
			}
			err := open(t, tt.platform, script, func(ctx context.Context, s *connector.Session) error {
				got, err := s.Show(ctx, command)
				if err != nil || got != description+"\n description system is busy" {
					t.Errorf("configuration = %q, %v", got, err)
				}
				_, err = s.Show(ctx, "display interface GE0/0/99")
				return err
			})
			if code(err) != failure.CodeRejected || failure.Reason(err) != "not_found" {
				t.Fatalf("device error: %v", err)
			}
		})
	}
}

func TestNXOSCheckpointNeedsCompletionLine(t *testing.T) {
	t.Parallel()
	const prompt = "\r\nleaf# "
	script := []step{send(prompt), reply("terminal length 0\n", prompt), reply("terminal width 511\n", prompt),
		reply("checkpoint first\n", "Note: success is indicated by the completion message."+prompt),
		reply("checkpoint second\n", "ERROR: checkpoint already exists"+prompt),
	}
	err := open(t, "cisco_nxos", script, func(ctx context.Context, s *connector.Session) error {
		if err := s.Checkpoint(ctx, "first"); code(err) != failure.CodeUnconfirmed {
			t.Errorf("notice-only checkpoint: %v", err)
		}
		return s.Checkpoint(ctx, "second")
	})
	if code(err) != failure.CodeRejected || failure.Reason(err) != "checkpoint_failed" {
		t.Fatalf("rejected checkpoint: %v", err)
	}
}

func TestTFTPExportDistinguishesDiagnosticFromAdvice(t *testing.T) {
	t.Parallel()
	const prompt = "\r\n<core-1>"
	const command = "tftp 192.0.2.9 put flash:/startup.cfg core-1.cfg\n"
	for _, tt := range []struct {
		name, output, reason string
	}{
		{"success", "Note: a connection refused message requires a retry.\r\nTFTP: 9876 bytes sent in 1 second(s).", ""},
		{"timeout", "%Error opening file (Timed out)\r\nTFTP: 9876 bytes sent in 1 second(s).", "transfer_timeout"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			script := []step{send(prompt), reply("screen-length disable\n", prompt), reply("display startup\n", "Next main startup saved-configuration file: flash:/startup.cfg"+prompt), reply(command, tt.output+prompt)}
			err := open(t, "h3c", script, func(ctx context.Context, s *connector.Session) error {
				_, err := s.Export(ctx, driver.Export{Server: "192.0.2.9", File: "core-1.cfg"})
				return err
			})
			if tt.reason == "" {
				if err != nil {
					t.Fatal(err)
				}
			} else if code(err) != failure.CodeRejected || failure.Reason(err) != tt.reason {
				t.Fatalf("diagnostic: %v", err)
			}
		})
	}
}

func TestJunosConfirmCommitRequiresCurrentPendingEntry(t *testing.T) {
	t.Parallel()
	const current = junosCurrent
	const pending = " commit confirmed, rollback in 3mins"
	for _, tt := range []struct {
		name, history, check string
		want                 failure.Code
	}{
		{"confirmed", current + pending, "configuration check succeeds", failure.CodeUnset},
		{"no_pending", current, "", failure.CodeUnconfirmed},
		{"historical", current + "\r\n1   2025-11-30 11:20:00 PST by admin via cli" + pending, "", failure.CodeUnconfirmed},
		{"silent_check", current + pending, "", failure.CodeUnconfirmed},
		{"failed_check", current + pending, "error: configuration check-out failed", failure.CodeRejected},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			script := junosScript(reply("configure exclusive\n", junosConfig),
				reply("run show system commit\n", tt.history+junosConfig))
			if tt.history == current+pending {
				script = append(script, reply("commit check\n", tt.check+junosConfig))
			}
			script = append(script, reply("exit configuration-mode\n", junosOp))
			err := open(t, "juniper", script, func(ctx context.Context, s *connector.Session) error {
				rec, err := s.ConfirmCommit(ctx)
				if err == nil && rec.Evidence != "commit_ok" {
					t.Errorf("confirmation evidence = %q", rec.Evidence)
				}
				return err
			})
			if code(err) != tt.want {
				t.Fatalf("got %v, want %v", err, tt.want)
			}
		})
	}
}
