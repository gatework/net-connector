package connector_test

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/gatework/expect"
	"github.com/gatework/expect/record"
	"github.com/gatework/net-connector/connector"
	"github.com/gatework/net-connector/connectortest"
	"github.com/gatework/net-connector/driver"
	"github.com/gatework/net-connector/terminal"
	"github.com/gatework/net-connector/transfer"
	"github.com/gatework/net-connector/transport"
	"github.com/gatework/net-connector/vendors"
	"github.com/gatework/netops/change"
	"github.com/gatework/netops/credential"
	"github.com/gatework/netops/failure"
	"github.com/gatework/netops/secret"
)

var h3cLogin = []step{
	send("<core-1>"),
	reply("screen-length disable\n", "screen-length disable\r\n<core-1>"),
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

// receiver is a transfer.Receiver whose upload "arrives" with fixed
// content.
type receiver struct {
	t      *testing.T
	data   string
	peer   netip.Addr
	stored string // optional replacement after the upload
	digest string // optional SHA-256 supplied by the receiver
}

func (r *receiver) Address() string { return "192.0.2.9" }

func (r *receiver) Reserve(label string, peer netip.Addr) (transfer.Reservation, error) {
	r.peer = peer
	return reservation{r: r, file: label + "-1.cfg"}, nil
}

type reservation struct {
	r    *receiver
	file string
}

func (v reservation) File() string { return v.file }
func (v reservation) Cancel()      {}
func (v reservation) Wait(context.Context) (transfer.Receipt, error) {
	p := filepath.Join(v.r.t.TempDir(), v.file)
	body := v.r.data
	if v.r.stored != "" {
		body = v.r.stored
	}
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		return transfer.Receipt{}, err
	}
	return transfer.Receipt{File: v.file, Path: p, Bytes: int64(len(v.r.data)), SHA256: v.r.digest, Peer: v.r.peer}, nil
}

func tftpDialer(t *testing.T, rcv transfer.Receiver, script []step) *connector.Dialer {
	t.Helper()
	d, err := connector.NewDialer(connector.Options{
		Registry:    vendors.Builtin(),
		Credentials: credential.Static{Username: "admin", Password: secret.New("s3cret"), EnablePassword: secret.New("en4ble")},
		Transport:   connectortest.NewDialer(t, script),
		Timeout:     2 * time.Second,
		Recorder:    record.Disabled(),
		Receiver:    rcv,
	})
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func iosExport(bytes string) []step {
	return []step{
		send("\r\nsw1#"),
		reply("terminal length 0\n", "terminal length 0\r\nsw1#"),
		reply("terminal width 511\n", "terminal width 511\r\nsw1#"),
		reply("copy running-config tftp:\n", "copy running-config tftp:\r\nAddress or name of remote host []? "),
		reply("192.0.2.9\n", "\r\nDestination filename [sw1-confg]? "),
		reply("sw1-1.cfg\n", "\r\n!!\r\n"+bytes+" bytes copied in 0.512 secs\r\nsw1#"),
		connectortest.Hangup("exit\n"),
	}
}

func TestBackupViaTFTP(t *testing.T) {
	t.Parallel()
	cfg := "hostname sw1\n!\nend\n"
	rcv := &receiver{t: t, data: cfg}
	d := tftpDialer(t, rcv, iosExport("19"))
	dv := dev("cisco_ios")
	dv.Name = "sw1"
	opErr, closeErr := d.Open(t.Context(), dv, func(ctx context.Context, s *connector.Session) error {
		if _, err := s.Backup(ctx, connector.BackupOptions{Via: connector.Via(255), Save: true}); code(err) != failure.CodeInvalid {
			t.Fatalf("unknown backup method: %v", err)
		}
		b, err := s.Backup(ctx, connector.BackupOptions{Via: connector.ViaTFTP})
		if err == nil && (b.Text != cfg || b.Received == nil || b.Device.Values["bytes"] != "19") {
			t.Errorf("backup = %+v", b)
		}
		return err
	})
	if opErr != nil || closeErr != nil {
		t.Fatal(opErr, closeErr)
	}
	if rcv.peer != dv.Mgmt {
		t.Errorf("reserved for %v", rcv.peer)
	}
}

func TestBackupSizeMismatch(t *testing.T) {
	t.Parallel()
	const body = "hostname sw1\n"
	sum := fmt.Sprintf("%X", sha256.Sum256([]byte(body)))
	for _, tc := range []struct{ name, count, stored, digest, reason string }{
		{name: "device size", count: "4123", reason: "size_mismatch"},
		{name: "device count overflow", count: "9223372036854775808", reason: "size_mismatch"},
		{name: "spool truncated", stored: "hostname", reason: "size_mismatch"},
		{name: "spool grew", stored: body + "!", reason: "size_mismatch"},
		{name: "spool changed at same size", stored: "hostname sw2\n", digest: sum, reason: "digest_mismatch"},
		{name: "malformed digest", digest: "ffff", reason: "digest_mismatch"},
		{name: "matching digest in uppercase", digest: sum},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			count := tc.count
			if count == "" {
				count = strconv.Itoa(len(body))
			}
			rcv := &receiver{t: t, data: body, stored: tc.stored, digest: tc.digest}
			d := tftpDialer(t, rcv, iosExport(count))
			dv := dev("cisco_ios")
			dv.Name = "sw1"
			opErr, closeErr := d.Open(t.Context(), dv, func(ctx context.Context, s *connector.Session) error {
				b, err := s.Backup(ctx, connector.BackupOptions{Via: connector.ViaTFTP})
				if tc.reason == "" && b.Text != body || tc.reason != "" && b.Text != "" {
					t.Fatalf("backup text = %q", b.Text)
				}
				return err
			})
			if closeErr != nil || (tc.reason == "" && opErr != nil) ||
				(tc.reason != "" && (code(opErr) != failure.CodeUnconfirmed || failure.Reason(opErr) != tc.reason)) {
				t.Fatalf("backup: %v, close: %v, want %q", opErr, closeErr, tc.reason)
			}
		})
	}
}

// fetching is a connectortest dialer whose devices also serve one file.
type fetching struct {
	*connectortest.Dialer
	data string
	path string
}

func (f *fetching) Fetch(_ context.Context, _ transport.Target, _ transport.Auth, path string, w io.Writer, _ int64) (int64, error) {
	f.path = path
	n, err := io.WriteString(w, f.data)
	return int64(n), err
}

func TestBackupViaSFTP(t *testing.T) {
	t.Parallel()
	cfg := "#\n sysname core-1\n#\nreturn\n"
	f := &fetching{Dialer: connectortest.NewDialer(t, append(append([]step{}, h3cLogin...), connectortest.Hangup("quit\n"))), data: cfg}
	o := options(t, transport.Retrying{Dialer: f})
	d, _ := connector.NewDialer(o)
	opErr, closeErr := d.Open(t.Context(), dev("h3c"), func(ctx context.Context, s *connector.Session) error {
		if _, err := s.Backup(ctx, connector.BackupOptions{Via: connector.ViaSFTP, Path: "flash:/a b.cfg"}); code(err) != failure.CodeInvalid {
			t.Errorf("unsafe path: %v", err)
		}
		b, err := s.Backup(ctx, connector.BackupOptions{Via: connector.ViaSFTP, Path: "flash:/startup.cfg"})
		if err == nil && (b.Text != cfg || b.Received.Bytes != int64(len(cfg)) || len(b.Received.SHA256) != 64) {
			t.Errorf("backup = %+v", b)
		}
		if err != nil {
			return err
		}
		f.data = "A\x00B"
		b, err = s.Backup(ctx, connector.BackupOptions{Via: connector.ViaSFTP, Path: "flash:/startup.cfg"})
		if err == nil && (string(b.Binary) != f.data || b.Text != "") {
			t.Error("binary SFTP backup lost its payload")
		}
		return err
	})
	if opErr != nil || closeErr != nil || f.path != "flash:/startup.cfg" {
		t.Fatal(opErr, closeErr, f.path)
	}
}
