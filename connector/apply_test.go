package connector_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/gatework/expect"
	"github.com/gatework/net-connector/connector"
	"github.com/gatework/net-connector/connectortest"
	"github.com/gatework/net-connector/driver"
	"github.com/gatework/net-connector/terminal"
	"github.com/gatework/netops/v2/change"
	"github.com/gatework/netops/v2/failure"
	"github.com/gatework/netops/v2/secret"
)

var h3cLogin = []step{
	send("<core-1>"),
	reply("screen-length disable\n", "screen-length disable\r\n<core-1>"),
}

func TestSession_ApplyValidatesWholeBatch(t *testing.T) {
	t.Parallel()
	nxLogin := []step{
		send("\r\nleaf-1# "),
		reply("terminal length 0\n", "terminal length 0\r\nleaf-1# "),
		reply("terminal width 511\n", "terminal width 511\r\nleaf-1# "),
	}
	for _, tt := range []struct {
		name, platform, checkpoint string
		login                      []step
	}{
		{name: "before configuration mode", platform: "h3c", login: h3cLogin},
		{name: "before checkpoint", platform: "cisco_nxos", checkpoint: "plan-7", login: nxLogin},
		{name: "before candidate", platform: "juniper", login: junosLogin},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			// Only login and logout are expected on the wire.
			err := open(t, tt.platform, slices.Clone(tt.login), func(ctx context.Context, s *connector.Session) error {
				rep, err := s.Apply(ctx, connector.ConfigSet{
					Lines:      change.Commands("vlan 8", "invalid\nline"),
					Checkpoint: tt.checkpoint,
				})
				if len(rep.Lines) != 0 || rep.Checkpoint != "" || rep.Commit != nil || rep.Saved || !s.Healthy() {
					t.Fatalf("invalid batch changed session or device: %+v", rep)
				}
				return err
			})
			if code(err) != failure.CodeInvalid {
				t.Fatalf("invalid batch: %v", err)
			}
		})
	}
}

func TestSession_ApplyPreservesRejectionOnDisconnect(t *testing.T) {
	t.Parallel()
	script := append(slices.Clone(h3cLogin),
		reply("system-view\n", "[core-1]"),
		reply("descr x\n", "descr x\r\n      ^\r\n % Unrecognized command found at '^' position.\r\n[core-1]"),
		connectortest.Hangup("return\n"),
	)
	opErr, closeErr := dialer(t, script).Open(t.Context(), dev("h3c"), func(ctx context.Context, s *connector.Session) error {
		rep, err := s.Apply(ctx, connector.ConfigSet{Lines: change.Commands("descr x"), Save: true})
		if rep.Rejected != 1 || rep.Saved || len(rep.Lines) != 1 || rep.Lines[0].Verdict != terminal.Rejected {
			t.Errorf("report = %+v", rep)
		}
		return err
	})
	want := []failure.Code{failure.CodeRejected, failure.CodeClosed}
	if !slices.Equal(failure.Classify(opErr), want) || failure.Reason(opErr) != "invalid_input" || closeErr != nil {
		t.Fatalf("operation = %v, close = %v", opErr, closeErr)
	}
}

func TestApplyStopsAtFirstRejection(t *testing.T) {
	t.Parallel()
	script := append(append([]step{}, h3cLogin...),
		reply("system-view\n", "system-view\r\nSystem View: return to User View with Ctrl+Z.\r\n[core-1]"),
		reply("interface GigabitEthernet1/0/1\n", "interface GigabitEthernet1/0/1\r\n[core-1-GigabitEthernet1/0/1]"),
		reply("descr x\n", "descr x\r\n      ^\r\n % Unrecognized command found at '^' position.\r\n[core-1-GigabitEthernet1/0/1]"),
		reply("return\n", "return\r\n<core-1>"),
	)
	var rep connector.ApplyReport
	err := open(t, "h3c", script, func(ctx context.Context, s *connector.Session) error {
		var err error
		rep, err = s.Apply(ctx, connector.ConfigSet{Lines: change.Commands("interface GigabitEthernet1/0/1", "descr x", "description never-sent"), Save: true})
		return err
	})
	if code(err) != failure.CodeRejected || failure.Reason(err) != "invalid_input" {
		t.Fatalf("err = %v", err)
	}
	if len(rep.Lines) != 2 || rep.Rejected != 1 || rep.Saved || rep.Lines[1].Verdict != terminal.Rejected {
		t.Fatalf("report = %+v", rep)
	}
}

func TestApplyStopsWhenConfigurationViewIsLost(t *testing.T) {
	t.Parallel()
	const first = "interface GigabitEthernet1/0/1"
	for _, tc := range []struct {
		name   string
		policy connector.OnError
	}{
		{"stop", connector.StopOnError},
		{"continue", connector.ContinueOnError},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			// The device returns to the operational prompt without an error.
			// Neither re-entry nor sending the description globally is safe.
			script := append(slices.Clone(h3cLogin),
				reply("system-view\n", "[core-1]"),
				reply(first+"\n", first+"\r\n<core-1>"),
			)
			err := open(t, "h3c", script, func(ctx context.Context, s *connector.Session) error {
				set := connector.ConfigSet{Lines: change.Commands(first, "description uplink"), OnError: tc.policy, Save: true}
				if err := s.PreflightApply(ctx, set); err != nil {
					t.Fatal(err)
				}
				rep, err := s.Apply(ctx, set)
				if len(rep.Lines) != 1 || !rep.Lines[0].Sent || rep.Lines[0].Command != first || rep.Accepted() != 1 ||
					rep.SaveStage != nil || rep.Saved || !s.Healthy() {
					t.Errorf("unexpected apply report or session state: %+v, healthy=%t", rep, s.Healthy())
				}
				return err
			})
			if code(err) != failure.CodeProtocol || failure.Reason(err) != "unexpected_mode" {
				t.Fatalf("mode lost: %v", err)
			}
		})
	}
}

func TestApplyAllowsSubviewAndFinalExit(t *testing.T) {
	t.Parallel()
	script := append(slices.Clone(h3cLogin),
		reply("system-view\n", "[core-1]"),
		reply("interface GigabitEthernet1/0/1\n", "[core-1-GigabitEthernet1/0/1]"),
		reply("description uplink\n", "[core-1-GigabitEthernet1/0/1]"),
		reply("return\n", "<core-1>"),
	)
	err := open(t, "h3c", script, func(ctx context.Context, s *connector.Session) error {
		lines := change.Commands("interface GigabitEthernet1/0/1", "description uplink", "return")
		rep, err := s.Apply(ctx, connector.ConfigSet{Lines: lines})
		if rep.Accepted() != len(lines) {
			t.Errorf("missing receipts: %+v", rep)
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestApplyContinuesAndSaves(t *testing.T) {
	t.Parallel()
	script := append(append([]step{}, h3cLogin...),
		reply("system-view\n", "system-view\r\n[core-1]"),
		reply("sysname core-1\n", "sysname core-1\r\n[core-1]"),
		reply("ntp-service unicast-server 192.0.2.1\n", "ntp-service unicast-server 192.0.2.1\r\n[core-1]"),
		reply("return\n", "return\r\n<core-1>"),
		reply("save force\n", "save force\r\nValidating file. Please wait....\r\nSaved the current configuration to mainboard device successfully.\r\n<core-1>"),
	)
	err := open(t, "h3c", script, func(ctx context.Context, s *connector.Session) error {
		rep, err := s.Apply(ctx, connector.ConfigSet{Lines: change.Commands("sysname core-1", "ntp-service unicast-server 192.0.2.1"), OnError: connector.ContinueOnError, Save: true})
		if err == nil && (!rep.Saved || len(rep.Lines) != 2) {
			t.Errorf("report = %+v", rep)
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestApplyRollsBackToCheckpoint(t *testing.T) {
	t.Parallel()
	script := []step{
		send("\r\nleaf-1# "),
		reply("terminal length 0\n", "terminal length 0\r\nleaf-1# "),
		reply("terminal width 511\n", "terminal width 511\r\nleaf-1# "),
		reply("checkpoint plan-7\n", "checkpoint plan-7\r\n.......Done\r\nleaf-1# "),
		reply("configure terminal\n", "configure terminal\r\nEnter configuration commands, one per line. End with CNTL/Z.\r\nleaf-1(config)# "),
		reply("vlan 10\n", "vlan 10\r\nleaf-1(config-vlan)# "),
		reply("nam x\n", "nam x\r\n                   ^\r\n% Invalid command at '^' marker.\r\nleaf-1(config-vlan)# "),
		reply("end\n", "end\r\nleaf-1# "),
		reply("rollback running-config checkpoint plan-7 atomic\n", "rollback running-config checkpoint plan-7 atomic\r\nRollback completed successfully.\r\nleaf-1# "),
	}
	err := open(t, "cisco_nxos", script, func(ctx context.Context, s *connector.Session) error {
		rep, err := s.Apply(ctx, connector.ConfigSet{Lines: change.Commands("vlan 10", "nam x"), OnError: connector.RollbackOnError, Checkpoint: "plan-7"})
		if !rep.RolledBack || rep.Checkpoint != "plan-7" {
			t.Errorf("report = %+v", rep)
		}
		return err
	})
	if code(err) != failure.CodeRejected {
		t.Fatalf("err = %v", err)
	}
}

func TestApplyRollbackNeedsCheckpoint(t *testing.T) {
	t.Parallel()
	err := open(t, "h3c", h3cLogin, func(ctx context.Context, s *connector.Session) error {
		_, err := s.Apply(ctx, connector.ConfigSet{Lines: change.Commands("sysname x"), OnError: connector.RollbackOnError, Checkpoint: "c1"})
		return err
	})
	if code(err) != failure.CodeUnsupported || failure.Reason(err) != "rollback_needs_checkpoint" {
		t.Fatalf("err = %v", err)
	}
}

func TestApplyRefusesUnsupportedProtectionBeforeWrite(t *testing.T) {
	t.Parallel()
	const panPrompt = "\r\nadmin@fw(active)> "
	panLogin := []step{send(panPrompt), reply("set cli pager off\n", panPrompt)}
	for _, tt := range []struct {
		name, platform, reason string
		login                  []step
		set                    connector.ConfigSet
	}{
		{"H3C confirmed commit", "h3c", "commit_options", h3cLogin, connector.ConfigSet{Commit: driver.CommitOptions{Confirm: 5}}},
		{"PAN-OS confirmed commit", "palo_alto", "confirmed_commit", panLogin, connector.ConfigSet{Commit: driver.CommitOptions{Confirm: 5}}},
		{"PAN-OS checkpoint", "palo_alto", "candidate_checkpoint", panLogin, connector.ConfigSet{Checkpoint: "before"}},
		{"PAN-OS rollback", "palo_alto", "rollback_needs_checkpoint", panLogin, connector.ConfigSet{Checkpoint: "before", OnError: connector.RollbackOnError}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			// The peer accepts only preparation and logout.
			err := open(t, tt.platform, slices.Clone(tt.login), func(ctx context.Context, s *connector.Session) error {
				set := tt.set
				set.Lines = change.Commands("set example")
				rep, err := s.Apply(ctx, set)
				if len(rep.Lines) != 0 || rep.Saved || rep.Commit != nil || !s.Healthy() {
					t.Fatalf("refused apply = %+v", rep)
				}
				return err
			})
			if code(err) != failure.CodeUnsupported || failure.Reason(err) != tt.reason {
				t.Fatalf("refusal = %v", err)
			}
		})
	}
}

func TestApplyUnansweredLine(t *testing.T) {
	t.Parallel()
	const sensitive = "description private-value"
	for _, tt := range []struct {
		name string
		last step
		code failure.Code
	}{
		{"partial disconnect", connectortest.Hangup(sensitive[:4]), failure.CodeClosed},
		{"complete disconnect", connectortest.Hangup(sensitive + "\n"), failure.CodeClosed},
		{"complete timeout", reply(sensitive+"\n", ""), failure.CodeTimeout},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			script := append(slices.Clone(h3cLogin),
				reply("system-view\n", "[core-1]"), reply("vlan 8\n", "[core-1]"), tt.last)
			opErr, closeErr := dialer(t, script).Open(t.Context(), dev("h3c"), func(ctx context.Context, s *connector.Session) error {
				if tt.code == failure.CodeTimeout {
					var cancel context.CancelFunc
					ctx, cancel = context.WithTimeout(ctx, 400*time.Millisecond)
					defer cancel()
				}
				rep, err := s.Apply(ctx, connector.ConfigSet{Lines: []change.Command{
					{Text: "vlan 8"}, {Text: sensitive, Sensitive: true}, {Text: "never sent"},
				}, Save: true})
				if len(rep.Lines) != 2 || rep.Rejected != 0 || rep.Saved {
					t.Fatalf("apply = %+v", rep)
				}
				first, last := rep.Lines[0], rep.Lines[1]
				if first.Line != 1 || first.Verdict != terminal.Accepted || !first.Sent || first.Written != len("vlan 8\n") {
					t.Errorf("acknowledged line = %+v", first)
				}
				if last.Line != 2 || last.Verdict != terminal.Unanswered || last.Command != secret.Mask || last.Failure != tt.code ||
					last.Written != len(tt.last.Want) || last.Sent != (last.Written == len(sensitive+"\n")) {
					t.Fatalf("unanswered line = %+v", last)
				}
				ce, ok := errors.AsType[*terminal.CommandError](err)
				if !ok || ce.WriteReceipt != last.WriteReceipt {
					t.Fatalf("error receipt = %v", err)
				}
				we, writeFailed := errors.AsType[*expect.WriteError](err)
				if writeFailed == last.Sent || (writeFailed && we.Written != last.Written) {
					t.Errorf("write error = %v", we)
				}
				if tt.code == failure.CodeTimeout && !errors.Is(err, context.DeadlineExceeded) {
					t.Errorf("lost deadline: %v", err)
				}
				if tt.code == failure.CodeClosed && last.Sent && !errors.Is(err, io.EOF) {
					t.Errorf("lost disconnect: %v", err)
				}
				data, marshalErr := json.Marshal(rep)
				if marshalErr != nil || strings.Contains(string(data)+err.Error(), "private-value") {
					t.Fatal("could not produce a redacted receipt")
				}
				return err
			})
			if code(opErr) != tt.code || closeErr != nil {
				t.Fatalf("operation %v; close %v", opErr, closeErr)
			}
		})
	}
}

func TestApplyModeFailureDoesNotCountBodyLine(t *testing.T) {
	t.Parallel()
	script := append(slices.Clone(h3cLogin), connectortest.Hangup("system-view\n"))
	opErr, closeErr := dialer(t, script).Open(t.Context(), dev("h3c"), func(ctx context.Context, s *connector.Session) error {
		rep, err := s.Apply(ctx, connector.ConfigSet{Lines: change.Commands("vlan 8")})
		if len(rep.Lines) != 0 || rep.Saved {
			t.Errorf("unattempted body = %+v", rep)
		}
		return err
	})
	if code(opErr) != failure.CodeClosed || closeErr != nil {
		t.Fatal(opErr, closeErr)
	}
}

func TestApplyCommitsCandidate(t *testing.T) {
	t.Parallel()
	script := []step{
		send("\r\n--- JUNOS 21.4R3 Kernel 64-bit\r\nadmin@mx1> "),
		reply("set cli screen-length 0\n", "set cli screen-length 0\r\nScreen length set to 0\r\n\r\nadmin@mx1> "),
		reply("set cli screen-width 0\n", "set cli screen-width 0\r\nScreen width set to 0\r\n\r\nadmin@mx1> "),
		reply("configure exclusive\n", "configure exclusive\r\nEntering configuration mode\r\n\r\n[edit]\r\nadmin@mx1# "),
		reply("run show system commit\n", junosCurrent+junosConfig),
		reply("set system host-name mx1\n", "set system host-name mx1\r\n\r\n[edit]\r\nadmin@mx1# "),
		reply("commit check\n", "commit check\r\nconfiguration check succeeds\r\n\r\n[edit]\r\nadmin@mx1# "),
		reply("commit\n", "commit\r\ncommit complete\r\n\r\n[edit]\r\nadmin@mx1# "),
		reply("exit configuration-mode\n", "exit configuration-mode\r\nExiting configuration mode\r\n\r\nadmin@mx1> "),
	}
	err := open(t, "juniper", script, func(ctx context.Context, s *connector.Session) error {
		rep, err := s.Apply(ctx, connector.ConfigSet{Lines: change.Commands("set system host-name mx1")})
		if err == nil && (rep.Commit == nil || rep.Commit.Evidence != "commit_ok") {
			t.Errorf("report = %+v", rep)
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	// A prompt without positive commit evidence is an unconfirmed outcome.
	script[7] = reply("commit\n", "commit\r\n[edit]\r\nadmin@mx1# ")
	err = open(t, "juniper", script, func(ctx context.Context, s *connector.Session) error {
		rep, err := s.Apply(ctx, connector.ConfigSet{Lines: change.Commands("set system host-name mx1")})
		if rep.Saved || rep.Commit == nil || len(rep.Commit.Responses) == 0 {
			t.Errorf("unconfirmed commit report = %+v", rep)
		}
		return err
	})
	if code(err) != failure.CodeUnconfirmed {
		t.Fatalf("commit without evidence: %v", err)
	}
}
