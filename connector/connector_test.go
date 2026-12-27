package connector_test

import (
	"context"
	"net/netip"
	"strings"
	"testing"
	"time"

	"go.uber.org/goleak"

	"github.com/gatework/net-connector/connector"
	"github.com/gatework/net-connector/connectortest"
	"github.com/gatework/net-connector/driver"
	"github.com/gatework/net-connector/terminal"
	"github.com/gatework/net-connector/vendors"
	"github.com/gatework/net-connector/vendors/cisco"
	"github.com/gatework/netops/v2/change"
	"github.com/gatework/netops/v2/credential"
	"github.com/gatework/netops/v2/device"
	"github.com/gatework/netops/v2/failure"
	"github.com/gatework/netops/v2/ops"
	"github.com/gatework/netops/v2/secret"
)

func TestMain(m *testing.M) { goleak.VerifyTestMain(m) }

type step = connectortest.Step

var (
	send  = connectortest.Send
	reply = connectortest.Reply
)

func dialer(t *testing.T, scripts ...[]step) *connector.Dialer {
	t.Helper()
	d, err := connector.NewDialer(connector.Options{
		Registry:    vendors.Builtin(),
		Credentials: credential.Static{Username: "admin", Password: secret.New("s3cret"), EnablePassword: secret.New("en4ble")},
		Transport:   connectortest.NewDialer(t, scripts...),
		Timeout:     2 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func TestNewDialerFromEnv(t *testing.T) {
	t.Parallel()
	opts := connector.Options{Registry: vendors.Builtin(), Transport: connectortest.NewDialer(t)}
	env := map[string]string{"EXPECT_RECORD": "invalid", "NC_DEVICE_USERNAME": "operator", "NC_DEVICE_PASSWORD": "test"}
	d, err := connector.NewDialerFromEnv(opts, env)
	delete(env, "NC_DEVICE_USERNAME")
	if err != nil || d.CheckCredentials(t.Context(), dev("cisco_nxos")) != nil {
		t.Fatalf("environment credentials with unrelated recording settings: %v", err)
	}
}

func dev(platform string) device.Device {
	names := map[string]string{
		"h3c": "core-1", "h3c_wireless": "ac-1", "cisco_ios": "sw1", "cisco_nxos": "leaf-1",
		"juniper": "mx1", "huawei": "HUAWEI", "palo_alto": "fw", "hillstone": "SG-6000", "centec": "core",
	}
	return device.Device{ID: "d1", Name: names[platform], Mgmt: netip.MustParseAddr("192.0.2.10"), Platform: platform}.Normalize()
}

// bye is the logout the session sends on Close; the device hangs up.
func bye(t *testing.T, platform string) []step {
	t.Helper()
	d, err := vendors.Builtin().Lookup(platform)
	if err != nil {
		t.Fatal(err)
	}
	if l := d.Grammar().Logout; l != "" {
		return []step{connectortest.Hangup(l + "\n")}
	}
	return nil
}

func open(t *testing.T, platform string, script []step, fn func(context.Context, *connector.Session) error) error {
	t.Helper()
	script = append(script, bye(t, platform)...)
	opErr, closeErr := dialer(t, script).Open(t.Context(), dev(platform), fn)
	if closeErr != nil {
		t.Errorf("close: %v", closeErr)
	}
	return opErr
}

func code(err error) failure.Code { return failure.Primary(err) }

func TestH3C(t *testing.T) {
	t.Parallel()
	script := []step{
		send("\r\n******************************************************************************\r\n* Copyright (c) 2004-2026 New H3C Technologies Co., Ltd. All rights reserved.*\r\n******************************************************************************\r\n\r\n<core-1>"),
		reply("screen-length disable\n", "screen-length disable\r\n<core-1>"),
		reply("display current-configuration\n", "display current-configuration\r\n#\r\n version 7.1.070, Release 6728P22\r\n#\r\n sysname core-1\r\n#\r\nreturn\r\n<core-1>"),
		reply("system-view\n", "system-view\r\nSystem View: return to User View with Ctrl+Z.\r\n[core-1]"),
		reply("interface GigabitEthernet1/0/1\n", "interface GigabitEthernet1/0/1\r\n[core-1-GigabitEthernet1/0/1]"),
		reply("descr To_core-2\n", "descr To_core-2\r\n      ^\r\n % Unrecognized command found at '^' position.\r\n[core-1-GigabitEthernet1/0/1]"),
		reply("description To_core-2_Gi1/0/1\n", "description To_core-2_Gi1/0/1\r\n[core-1-GigabitEthernet1/0/1]"),
		reply("return\n", "return\r\n<core-1>"),
		reply("save force\n", "save force\r\nValidating file. Please wait.........\r\nSaved the current configuration to mainboard device successfully.\r\n<core-1>"),
		reply("display startup\n", "display startup\r\n MainBoard: \r\n Current startup saved-configuration file: flash:/startup.cfg\r\n Next main startup saved-configuration file: flash:/core-1.cfg\r\n Next backup startup saved-configuration file: NULL\r\n<core-1>"),
		reply("tftp 192.0.2.9 put flash:/core-1.cfg core-1.cfg\n", "tftp 192.0.2.9 put flash:/core-1.cfg core-1.cfg\r\n  % Total    % Received % Xferd  Average Speed   Time    Time     Time  Current\r\n100  9876    0     0  100  9876      0   9876 --:--:-- --:--:-- --:--:--  9876\r\nTFTP: 9876 bytes sent in 1 second(s).\r\nFile uploaded successfully.\r\n<core-1>"),
	}
	err := open(t, "h3c", script, func(ctx context.Context, s *connector.Session) error {
		if s.Host() != "core-1" {
			t.Errorf("host = %q", s.Host())
		}
		cfg, err := s.Config(ctx)
		if err != nil || cfg != "#\n version 7.1.070, Release 6728P22\n#\n sysname core-1\n#\nreturn" {
			t.Errorf("config %q %v", cfg, err)
		}
		for _, c := range []string{"system-view", "interface GigabitEthernet1/0/1"} {
			if err := s.Write(ctx, change.Command{Text: c}); err != nil {
				t.Fatalf("%s: %v", c, err)
			}
		}
		if err := s.Write(ctx, change.Command{Text: "descr To_core-2"}); code(err) != failure.CodeRejected || failure.Reason(err) != "invalid_input" {
			t.Errorf("rejected write: %v", err)
		}
		for _, c := range []string{"description To_core-2_Gi1/0/1", "return"} {
			if err := s.Write(ctx, change.Command{Text: c}); err != nil {
				t.Fatalf("%s: %v", c, err)
			}
		}
		if _, err := s.Save(ctx); err != nil {
			t.Errorf("save: %v", err)
		}
		rec, err := s.Export(ctx, driver.Export{Server: "192.0.2.9", File: "core-1.cfg"})
		if err != nil || rec.Values["bytes"] != "9876" || rec.Values["startup"] != "flash:/core-1.cfg" {
			t.Errorf("export: %+v %v", rec, err)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestCiscoIOSEnableAndExport(t *testing.T) {
	t.Parallel()
	script := []step{
		send("\r\nUser Access Verification\r\n\r\nsw1>"),
		reply("enable\n", "enable\r\nPassword: "),
		reply("en4ble\n", "\r\nsw1#"),
		reply("terminal length 0\n", "terminal length 0\r\nsw1#"),
		reply("terminal width 511\n", "terminal width 511\r\nsw1#"),
		reply("copy running-config tftp:\n", "copy running-config tftp:\r\nAddress or name of remote host []? "),
		reply("192.0.2.9\n", "\r\nDestination filename [sw1-confg]? "),
		reply("sw1.cfg\n", "\r\n!!\r\n4123 bytes copied in 0.512 secs (8053 bytes/sec)\r\nsw1#"),
		reply("copy running-config startup-config\n", "copy running-config startup-config\r\nDestination filename [startup-config]? "),
		reply("\n", "\r\nBuilding configuration...\r\n[OK]\r\nsw1#"),
	}
	err := open(t, "cisco_ios", script, func(ctx context.Context, s *connector.Session) error {
		rec, err := s.Export(ctx, driver.Export{Server: "192.0.2.9", File: "sw1.cfg"})
		if err != nil || rec.Values["bytes"] != "4123" {
			t.Errorf("export: %+v %v", rec, err)
		}
		_, saveErr := s.Save(ctx)
		return saveErr
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestNXOSCheckpoint(t *testing.T) {
	t.Parallel()
	script := []step{
		send("\r\nCisco Nexus Operating System (NX-OS) Software\r\nleaf-1# "),
		reply("terminal length 0\n", "terminal length 0\r\nleaf-1# "),
		reply("terminal width 511\n", "terminal width 511\r\nleaf-1# "),
		reply("checkpoint pre-change\n", "checkpoint pre-change\r\n.......Done\r\nleaf-1# "),
		reply("rollback running-config checkpoint pre-change atomic\n", "rollback running-config checkpoint pre-change atomic\r\nNote: Applying config parallelly may fail Rollback verification\r\nCollecting Running-Config\r\n#Generating Rollback Patch\r\nRollback completed successfully.\r\n\r\nleaf-1# "),
	}
	err := open(t, "cisco_nxos", script, func(ctx context.Context, s *connector.Session) error {
		if !s.CanCheckpoint() {
			t.Fatal("nx-os declares checkpoints")
		}
		if err := s.Checkpoint(ctx, "pre-change"); err != nil {
			return err
		}
		return s.Rollback(ctx, "pre-change")
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestHuaweiSaveAnswersOnlyItsQuestion(t *testing.T) {
	t.Parallel()
	script := []step{
		send("\r\nInfo: The max number of VTY users is 10.\r\n<HUAWEI>"),
		reply("screen-length 0 temporary\n", "screen-length 0 temporary\r\nInfo: The configuration takes effect on the current user terminal interface only.\r\n<HUAWEI>"),
		reply("save\n", "save\r\nThe current configuration will be written to the device.\r\nAre you sure to continue?[Y/N]"),
		reply("Y\n", "Y\r\nNow saving the current configuration to the slot 0.\r\nInfo: Save the configuration successfully.\r\n<HUAWEI>"),
		reply("reboot\n", "reboot\r\nInfo: The system is now comparing the configuration, please wait.\r\nSystem will reboot! Continue ? [y/n]:"),
		reply("\x03", "\r\n<HUAWEI>"),
	}
	err := open(t, "huawei", script, func(ctx context.Context, s *connector.Session) error {
		if _, err := s.Save(ctx); err != nil {
			return err
		}
		// The same Y/N shape outside the save procedure is never answered.
		if err := s.Write(ctx, change.Command{Text: "reboot"}); code(err) != failure.CodeInteraction {
			t.Errorf("reboot: %v", err)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestJunosCommit(t *testing.T) {
	t.Parallel()
	script := []step{
		send("--- JUNOS 21.4R3 built 2026-01-01\r\nadmin@mx1> "),
		reply("set cli screen-length 0\n", "set cli screen-length 0\r\nScreen length set to 0\r\n\r\nadmin@mx1> "),
		reply("set cli screen-width 0\n", "set cli screen-width 0\r\nScreen width set to 0\r\n\r\nadmin@mx1> "),
		reply("configure exclusive\n", "configure exclusive\r\nwarning: uncommitted changes will be discarded on exit\r\nEntering configuration mode\r\n\r\n[edit]\r\nadmin@mx1# "),
		reply("run show system commit\n", junosCurrent+junosConfig),
		reply("set interfaces ge-0/0/1 description uplink\n", "set interfaces ge-0/0/1 description uplink\r\n\r\n[edit]\r\nadmin@mx1# "),
		reply("commit check\n", "commit check\r\nconfiguration check succeeds\r\n\r\n[edit]\r\nadmin@mx1# "),
		reply("commit\n", "commit\r\ncommit complete\r\n\r\n[edit]\r\nadmin@mx1# "),
		reply("exit configuration-mode\n", "exit configuration-mode\r\nExiting configuration mode\r\n\r\nadmin@mx1> "),
	}
	err := open(t, "juniper", script, func(ctx context.Context, s *connector.Session) error {
		rec, err := s.Commit(ctx, []string{"set interfaces ge-0/0/1 description uplink"}, driver.CommitOptions{})
		if err == nil && rec.Evidence != "commit_ok" {
			t.Errorf("evidence %q", rec.Evidence)
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestJunosCommitCheckFailureLeavesCandidate(t *testing.T) {
	t.Parallel()
	script := []step{
		send("admin@mx1> "),
		reply("set cli screen-length 0\n", "set cli screen-length 0\r\nScreen length set to 0\r\n\r\nadmin@mx1> "),
		reply("set cli screen-width 0\n", "set cli screen-width 0\r\nScreen width set to 0\r\n\r\nadmin@mx1> "),
		reply("configure exclusive\n", "configure exclusive\r\nEntering configuration mode\r\n\r\n[edit]\r\nadmin@mx1# "),
		reply("run show system commit\n", junosCurrent+junosConfig),
		reply("set protocols ospf area 0 interface ge-0/0/9\n", "set protocols ospf area 0 interface ge-0/0/9\r\n\r\n[edit]\r\nadmin@mx1# "),
		reply("commit check\n", "commit check\r\n[edit protocols ospf]\r\n  'area 0.0.0.0'\r\n    interface ge-0/0/9: interface not found\r\nerror: configuration check-out failed\r\n\r\n[edit]\r\nadmin@mx1# "),
		reply("exit configuration-mode\n", "exit configuration-mode\r\nThe configuration has been changed but not committed\r\nExit with uncommitted changes? [yes,no] (yes) "),
		reply("yes\n", "\r\nExiting configuration mode\r\n\r\nadmin@mx1> "),
	}
	err := open(t, "juniper", script, func(ctx context.Context, s *connector.Session) error {
		_, err := s.Commit(ctx, []string{"set protocols ospf area 0 interface ge-0/0/9"}, driver.CommitOptions{})
		return err
	})
	if code(err) != failure.CodeRejected || failure.Reason(err) != "commit_check_failed" {
		t.Fatalf("err = %v", err)
	}
}

func TestPANOSPassiveRefusesWrites(t *testing.T) {
	t.Parallel()
	script := []step{
		send("Do you acknowledge the terms of use? (Enter yes/no) "),
		reply("yes\n", "\r\nadmin@fw-1(passive)> "),
		reply("set cli pager off\n", "set cli pager off\r\n\r\nadmin@fw-1(passive)> "),
	}
	err := open(t, "palo_alto", script, func(ctx context.Context, s *connector.Session) error {
		if st := s.State(); st.Role != "passive" || st.Writable {
			t.Errorf("state = %+v", st)
		}
		if err := s.Write(ctx, change.Command{Text: "set deviceconfig system hostname x"}); code(err) != failure.CodeUnsupported {
			t.Errorf("write on passive: %v", err)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestHillstoneSave(t *testing.T) {
	t.Parallel()
	script := []step{
		send("\r\nSG-6000(M)# "),
		reply("terminal length 0\n", "terminal length 0\r\nSG-6000(M)# "),
		reply("save all\n", "save all\r\nSave configuration, are you sure? [y]/n: "),
		reply("y\n", "y\r\nSaving configuration is finished\r\nSG-6000(M)# "),
	}
	err := open(t, "hillstone", script, func(ctx context.Context, s *connector.Session) error {
		if st := s.State(); st.Role != "master" || !st.Writable {
			t.Errorf("state = %+v", st)
		}
		_, saveErr := s.Save(ctx)
		return saveErr
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestHillstoneBackupAdmitsOnlyReads(t *testing.T) {
	t.Parallel()
	script := []step{
		send("SG-6000(B)# "),
		reply("terminal length 0\n", "\r\nSG-6000(B)# "),
		reply("show clock\n", "show clock\r\n08:00 UTC\r\nSG-6000(B)# "),
		reply("export configuration startup to tftp server 192.0.2.9 vrouter mgt-vr backup.cfg\n", "Export ok, target file name backup.cfg\r\nSG-6000(B)# "),
		reply("export configuration startup to tftp server 192.0.2.9 vrouter mgt-vr backup-1.cfg\n", "Export ok, target file name backup-1.cfg\r\nSG-6000(B)# "),
	}
	rcv := &receiver{t: t, data: "sysname backup\n"}
	target := dev("hillstone")
	target.Name = "backup"
	d := tftpDialer(t, rcv, append(script, bye(t, "hillstone")...))
	opErr, closeErr := d.Open(t.Context(), target, func(ctx context.Context, s *connector.Session) error {
		if got, err := s.Show(ctx, "show clock"); err != nil || got != "08:00 UTC" {
			t.Fatalf("backup read = %q, %v", got, err)
		}
		requireBackup := func(err error) {
			t.Helper()
			if code(err) != failure.CodeUnsupported || failure.Reason(err) != "ha_backup" {
				t.Fatalf("backup operation = %v", err)
			}
		}
		_, saveErr := s.Save(ctx)
		requireBackup(saveErr)
		if rcv.peer.IsValid() {
			t.Fatal("write guard ran after reserving the upload")
		}
		rec, err := s.Export(ctx, driver.Export{Server: "192.0.2.9", File: "backup.cfg"})
		if err != nil || rec.Evidence != "file_sent" {
			t.Fatalf("standby export = %+v, %v", rec, err)
		}
		backup, err := s.Backup(ctx, connector.BackupOptions{Via: connector.ViaTFTP})
		if err != nil || backup.Text != rcv.data || backup.Received == nil {
			t.Fatalf("standby backup = %+v, %v", backup, err)
		}
		_, err = s.Commit(ctx, []string{"test"}, driver.CommitOptions{})
		requireBackup(err)
		_, err = s.ConfirmCommit(ctx, connector.CommitProof{})
		requireBackup(err)
		for _, cmd := range []terminal.Command{
			{Text: "configure"},
			{Text: "show clock", Mode: terminal.ModeConfig},
			{Text: "show clock", Rules: []terminal.Rule{{Name: "reply", Pattern: "Continue", Reply: terminal.Enter()}}},
			{Text: "show clock", Allow: terminal.RiskDisruptive},
			{Text: "show clock ; show version"},
		} {
			_, err := s.Run(ctx, cmd)
			requireBackup(err)
		}
		_, err = s.Show(ctx, "configure")
		requireBackup(err)
		c, err := s.Collect(ctx, []string{"show clock", "configure"}, nil)
		requireBackup(err)
		if len(c.Outputs) != 1 || c.Outputs[0].Command != "configure" || c.Outputs[0].Failure != failure.CodeUnsupported {
			t.Fatalf("backup capture = %+v", c)
		}
		return nil
	})
	if opErr != nil || closeErr != nil {
		t.Fatal(opErr, closeErr)
	}
}

func TestDialChecksRoleBeforeSitePreparation(t *testing.T) {
	t.Parallel()
	d, err := connector.NewDialer(connector.Options{
		Registry: vendors.Builtin(), Credentials: credential.Static{Username: "test", Password: secret.New("test")},
		Transport: connectortest.NewDialer(t, []step{
			send("SG-6000(B)# "), reply("terminal length 0\n", "\r\nSG-6000(B)# "), connectortest.Hangup("exit\n"),
		}),
		Preparation: map[string][]string{"hillstone": {"configure"}},
		Timeout:     time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.Dial(t.Context(), dev("hillstone")); code(err) != failure.CodeUnsupported || failure.Reason(err) != "ha_backup" {
		t.Fatalf("site preparation on backup = %v", err)
	}
}

type standbyNXOS struct{ cisco.NXOS }

func (standbyNXOS) AfterLogin(_, _ string) (driver.LoginState, error) {
	return driver.LoginState{Role: "standby"}, nil
}

func TestStandbyCheckpointAndRollback(t *testing.T) {
	t.Parallel()
	reg, err := driver.NewRegistry(standbyNXOS{cisco.NewNXOS()})
	if err != nil {
		t.Fatal(err)
	}
	d, err := connector.NewDialer(connector.Options{
		Registry: reg, Credentials: credential.Static{Username: "test", Password: secret.New("test")},
		Transport: connectortest.NewDialer(t, []step{
			send("leaf#"), reply("terminal length 0\n", "\r\nleaf#"), reply("terminal width 511\n", "\r\nleaf#"), connectortest.Hangup("exit\n"),
		}), Timeout: time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	s, err := d.Dial(t.Context(), dev("cisco_nxos"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	for _, f := range []func(context.Context, string) error{s.Checkpoint, s.Rollback} {
		if err := f(t.Context(), "pre-change"); code(err) != failure.CodeUnsupported || failure.Reason(err) != "ha_standby" {
			t.Fatalf("standby checkpoint operation = %v", err)
		}
	}
}

func TestFortiGateDisclaimerAndPager(t *testing.T) {
	t.Parallel()
	script := []step{
		send("WARNING: authorised use only\r\n(Press 'a' to accept):"),
		reply("a", "\r\nFGT-1 # "),
		reply("show full-configuration\n", "show full-configuration\r\nconfig system global\r\n    set hostname \"FGT-1\"\r\n--More-- "),
		reply(" ", "\r\nend\r\n\r\nFGT-1 # "),
	}
	err := open(t, "fortinet", script, func(ctx context.Context, s *connector.Session) error {
		cfg, err := s.Config(ctx)
		if err == nil && cfg != "config system global\n    set hostname \"FGT-1\"\nend" {
			t.Errorf("config = %q", cfg)
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestRadwareStandby(t *testing.T) {
	t.Parallel()
	script := []step{
		send("Alteon Application Switch\r\nHA State: STANDBY\r\nConfirm seeing above note [y]: "),
		reply("y\n", "\r\n>> Main# "),
	}
	err := open(t, "radware", script, func(_ context.Context, s *connector.Session) error {
		if st := s.State(); st.Role != "standby" || st.Writable {
			t.Errorf("state = %+v", st)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestCollect(t *testing.T) {
	t.Parallel()
	script := []step{
		send("<ac-1>"),
		reply("screen-length disable\n", "screen-length disable\r\n<ac-1>"),
		reply("display wlan client\n", "display wlan client\r\nTotal number of clients: 0\r\n<ac-1>"),
		reply("display wlan bogus\n", "display wlan bogus\r\n            ^\r\n % Unrecognized command found at '^' position.\r\n<ac-1>"),
		connectortest.Hangup("quit\n"),
	}
	d := dialer(t, script)
	var c ops.Session
	opErr, closeErr := d.Port().Open(t.Context(), dev("h3c_wireless"), func(ctx context.Context, s ops.Session) error {
		c = s
		got, err := s.Collect(ctx, []string{"display wlan client", "display wlan bogus"}, nil)
		if err != nil {
			return err
		}
		if len(got.Outputs) != 2 || !got.Outputs[0].OK() || got.Outputs[1].Failure != failure.CodeRejected || got.Prompt != "<ac-1>" {
			t.Errorf("capture = %+v", got)
		}
		lines, _ := got.Outputs[0].Body(ctx, nil)
		if len(lines) != 1 || lines[0].Text != "Total number of clients: 0" {
			t.Errorf("body = %+v", lines)
		}
		return nil
	})
	if opErr != nil || closeErr != nil || c == nil {
		t.Fatal(opErr, closeErr)
	}
}

func TestDialFailures(t *testing.T) {
	t.Parallel()
	d := dialer(t)
	if _, err := d.Dial(t.Context(), dev("acme")); code(err) != failure.CodeUnsupported {
		t.Errorf("unknown platform: %v", err)
	}
	nd, _ := connector.NewDialer(connector.Options{Registry: vendors.Builtin(), Credentials: credential.Chain{}, Transport: connectortest.NewDialer(t)})
	if _, err := nd.Dial(t.Context(), dev("h3c")); code(err) != failure.CodeNoCreds {
		t.Errorf("no credentials: %v", err)
	}
	if nd.CheckCredentials(t.Context(), dev("h3c")) == nil {
		t.Error("CheckCredentials without credentials")
	}
}

func TestReadOnly(t *testing.T) {
	t.Parallel()
	nx, _ := vendors.Builtin().Lookup("cisco_nxos")
	if !connector.ReadOnly(nx, "show run | include hostname") || connector.ReadOnly(nx, "copy run start") {
		t.Error("ReadOnly")
	}
}

// panConfig is the guarded PAN-OS read; before and after are the bodies of
// the two "show config diff" commands.
func panConfig(before, after string) []step {
	return []step{
		send("admin@fw> "),
		reply("set cli pager off\n", "set cli pager off\r\n\r\nadmin@fw> "),
		reply("set cli config-output-format set\n", "set cli config-output-format set\r\n\r\nadmin@fw> "),
		reply("show config diff\n", "show config diff\r\n"+before+"\r\nadmin@fw> "),
		reply("configure\n", "configure\r\nEntering configuration mode\r\n[edit]\r\nadmin@fw# "),
		reply("show\n", "show\r\nset deviceconfig system hostname fw\r\nset rulebase security rules allow-dns action allow\r\n[edit]\r\nadmin@fw# "),
		reply("exit\n", "exit\r\nExiting configuration mode\r\nadmin@fw> "),
		reply("show config diff\n", "show config diff\r\n"+after+"\r\nadmin@fw> "),
	}
}

func TestPANOSConfigRead(t *testing.T) {
	t.Parallel()
	err := open(t, "palo_alto", panConfig("", ""), func(ctx context.Context, s *connector.Session) error {
		cfg, err := s.Config(ctx)
		if err == nil && cfg != "set deviceconfig system hostname fw\nset rulebase security rules allow-dns action allow" {
			t.Errorf("config = %q", cfg)
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestPANOSConfigRefusesUncommittedCandidate(t *testing.T) {
	t.Parallel()
	err := open(t, "palo_alto", panConfig("+ set rulebase security rules temp action allow", ""), func(ctx context.Context, s *connector.Session) error {
		_, raw, err := s.ConfigCapture(ctx)
		body, ok := raw.Output("show")
		guard, checked := raw.Output("show config diff")
		if !ok || body.Failure != failure.CodeIncomplete || !checked || !guard.OK() {
			t.Fatal("candidate status must invalidate the body and preserve the guard reply")
		}
		return err
	})
	if code(err) != failure.CodeIncomplete {
		t.Fatalf("err = %v", err)
	}
}

// An HA backup refuses every change before sending it, and still exports.
func TestHillstoneBackupRefusesChanges(t *testing.T) {
	t.Parallel()
	script := []step{
		send("\r\nSG-6000(B)# "),
		reply("terminal length 0\n", "terminal length 0\r\nSG-6000(B)# "),
	}
	err := open(t, "hillstone", script, func(ctx context.Context, s *connector.Session) error {
		if _, err := s.Save(ctx); code(err) != failure.CodeUnsupported || failure.Reason(err) != "ha_backup" {
			t.Errorf("save on backup: %v", err)
		}
		if err := s.Write(ctx, change.Command{Text: "hostname x"}); code(err) != failure.CodeUnsupported {
			t.Errorf("write on backup: %v", err)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// A configuration without its closing line is not a backup.
func TestTruncatedConfig(t *testing.T) {
	t.Parallel()
	script := []step{
		send("\r\nsw1#"),
		reply("terminal length 0\n", "terminal length 0\r\nsw1#"),
		reply("terminal width 511\n", "terminal width 511\r\nsw1#"),
		reply("show running-config\n", "show running-config\r\nBuilding configuration...\r\n\r\nCurrent configuration : 1200 bytes\r\n!\r\nhostname sw1\r\n!\r\ninterface Gi0/1\r\nsw1#"),
	}
	err := open(t, "cisco_ios", script, func(ctx context.Context, s *connector.Session) error {
		_, raw, err := s.ConfigCapture(ctx)
		if len(raw.Outputs) != 1 || raw.Outputs[0].Failure != failure.CodeIncomplete || raw.Outputs[0].Raw == "" ||
			raw.Outputs[0].RecordedPrompts == nil || raw.Outputs[0].RecordedPrompts.After == "" {
			t.Fatal("truncated configuration must retain its transcript and failure")
		}
		return err
	})
	if code(err) != failure.CodeIncomplete || failure.Reason(err) != "config_truncated" {
		t.Fatalf("err = %v", err)
	}
}

func TestRadwareTablePager(t *testing.T) {
	t.Parallel()
	script := []step{send(">> Main# "), reply("/info/l2/fdb/dump\n", "/info/l2/fdb/dump\r\nfirst\r\nPress q to quit, any other key to continue"), reply(" ", "\r\nsecond\r\n>> Main# ")}
	err := open(t, "radware", script, func(ctx context.Context, s *connector.Session) error {
		out, err := s.Show(ctx, "/info/l2/fdb/dump")
		if err == nil && (!strings.Contains(out, "first") || !strings.Contains(out, "second") || strings.Contains(out, "Press q")) {
			t.Fatalf("page result %q", out)
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
}
