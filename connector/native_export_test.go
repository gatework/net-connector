package connector_test

import (
	"context"
	"encoding/json"
	"net/netip"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gatework/net-connector/connector"
	"github.com/gatework/net-connector/driver"
	"github.com/gatework/net-connector/terminal"
	"github.com/gatework/net-connector/transfer"
	"github.com/gatework/netops/v2/failure"
	"github.com/gatework/netops/v2/secret"
)

func TestExportRejectsNegativeTimeoutBeforePreparation(t *testing.T) {
	t.Parallel()
	err := open(t, "h3c", slices.Clone(h3cLogin), func(ctx context.Context, s *connector.Session) error {
		rec, err := s.Export(ctx, driver.Export{Server: "192.0.2.9", File: "core.cfg", Timeout: -1})
		if len(rec.Responses) != 0 || !s.Healthy() {
			t.Fatal("invalid timeout changed session or device")
		}
		return err
	})
	if code(err) != failure.CodeInvalid {
		t.Fatalf("invalid timeout: %v", err)
	}
}

func TestExportBoundsOnlyTransfer(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		// The startup query is slower than the transfer's entire budget.
		script := append(slices.Clone(h3cLogin),
			step{Want: "display startup\n", Wait: 1500 * time.Millisecond, Send: "Next main startup saved-configuration file: flash:/startup.cfg\r\n<core-1>"},
			step{Want: "tftp 192.0.2.9 put flash:/startup.cfg core.cfg\n"},
		)
		op, closed := dialer(t, script).Open(t.Context(), dev("h3c"), func(ctx context.Context, s *connector.Session) error {
			rec, err := s.Export(ctx, driver.Export{Server: "192.0.2.9", File: "core.cfg", Timeout: time.Second})
			if len(rec.Responses) != 2 || !rec.Responses[0].OK() {
				t.Fatalf("missing preparation: %v", err)
			}
			transfer := rec.Responses[1]
			if !transfer.Sent || transfer.Verdict != terminal.Unanswered || transfer.Duration != time.Second || s.Healthy() {
				t.Fatalf("sent=%t verdict=%v duration=%v healthy=%t", transfer.Sent, transfer.Verdict, transfer.Duration, s.Healthy())
			}
			return err
		})
		if code(op) != failure.CodeTimeout || closed != nil {
			t.Fatalf("export: %v, close: %v", op, closed)
		}
	})
}

func TestJunosRemoteExportPasswordIsScopedAndMasked(t *testing.T) {
	password := "transfer-secret"
	script := []step{send("admin@j1>"), reply("set cli screen-length 0\n", "\r\nadmin@j1>"), reply("set cli screen-width 0\n", "\r\nadmin@j1>"), reply("show configuration | save scp://backup@192.0.2.9/j1.cfg\n", "Password:"), reply(password+"\n", "\r\n"+password+"\r\nWrote 12 lines of output to 'scp://backup@192.0.2.9/j1.cfg'\r\nadmin@j1>")}
	err := open(t, "juniper", script, func(ctx context.Context, s *connector.Session) error {
		rec, e := s.Export(ctx, driver.Export{Protocol: "scp", Server: "192.0.2.9", File: "j1.cfg", Username: "backup", Password: secret.New(password)})
		body, _ := json.Marshal(rec)
		if strings.Contains(string(body), password) {
			t.Fatal("receipt leaked password")
		}
		for _, r := range rec.Responses {
			if strings.Contains(r.Text(), password) {
				t.Fatal("body leaked password")
			}
		}
		return e
	})
	if err != nil {
		t.Fatal(err)
	}
}
func TestFortiExportRequiresPositiveEvidence(t *testing.T) {
	for _, success := range []bool{true, false} {
		t.Run(map[bool]string{true: "confirmed", false: "prompt_only"}[success], func(t *testing.T) {
			body := ""
			if success {
				body = "Send config file to tftp server OK\r\n"
			}
			script := []step{send("f1 #"), reply("execute backup full-config tftp f1.cfg 192.0.2.9\n", "\r\n"+body+"f1 #")}
			err := open(t, "fortinet", script, func(ctx context.Context, s *connector.Session) error {
				_, e := s.Export(ctx, driver.Export{Server: "192.0.2.9", File: "f1.cfg"})
				return e
			})
			if success && err != nil || !success && failure.Primary(err) != failure.CodeUnconfirmed {
				t.Fatalf("%v", err)
			}
		})
	}
}

func TestAdditionalNativeExports(t *testing.T) {
	for _, tt := range []struct{ platform, prompt, prepare, file, command, success string }{
		{"centec", "s1#", "terminal length 0", "test.cfg", "copy running-config tftp://192.0.2.9/test.cfg", "Sent 120 bytes in 1 second."},
		{"hillstone", "s1#", "terminal length 0", "test.cfg", "export configuration startup to tftp server 192.0.2.9 vrouter mgt-vr test.cfg", "Export ok, target file name test.cfg"},
		{"palo_alto", "admin@s1>", "set cli pager off", "running-config.xml", "tftp export configuration to 192.0.2.9 from running-config.xml", "Sent 120 bytes in 1 secs"},
		{"radware", ">> Main#", "", "test.cfg", "/cfg/ptcfg 192.0.2.9 -tftp", "Current config successfully transferred to 192.0.2.9:test.cfg"},
	} {
		t.Run(tt.platform, func(t *testing.T) {
			type response struct{ name, output, reason string }
			cases := []response{{"confirmed", tt.success, ""}, {"prompt_only", "", string(terminal.ReasonNoEvidence)}}
			if strings.HasPrefix(tt.success, "Sent ") {
				cases = append(cases,
					response{"partial report", "Sent 120 bytes before interruption", string(terminal.ReasonNoEvidence)},
					response{"invalid time", "Sent 120 bytes in 1..2 seconds.", string(terminal.ReasonNoEvidence)})
			}
			if wrong := strings.Replace(tt.success, tt.file, "other.cfg", 1); wrong != tt.success {
				cases = append(cases, response{"wrong filename", wrong, "destination_mismatch"},
					response{"conflicting filenames", tt.success + "\r\n" + wrong, string(terminal.ReasonNoEvidence)})
			}
			for _, tc := range cases {
				t.Run(tc.name, func(t *testing.T) {
					script := []step{send(tt.prompt)}
					if tt.prepare != "" {
						script = append(script, reply(tt.prepare+"\n", "\r\n"+tt.prompt))
					}
					output := ""
					if tc.output != "" {
						output = tc.output + "\r\n"
					}
					script = append(script, reply(tt.command+"\n", "\r\n"+output+tt.prompt))
					var finished connector.Event
					d := hooked(t, append(script, bye(t, tt.platform)...), func(_ context.Context, e connector.Event) {
						if e.Kind == connector.OperationFinished && e.Op == connector.OpExport {
							finished = e
						}
					})
					err, closeErr := d.Open(t.Context(), dev(tt.platform), func(ctx context.Context, s *connector.Session) error {
						_, e := s.Export(ctx, driver.Export{Server: "192.0.2.9", File: tt.file})
						return e
					})
					if closeErr != nil {
						t.Fatalf("close: %v", closeErr)
					}
					if finished.Op != connector.OpExport || finished.Confirmed != (tc.reason == "") || finished.Reason != tc.reason {
						t.Errorf("export event = %+v, want reason %q", finished, tc.reason)
					}
					if tc.reason == "" && err != nil || tc.reason != "" && (code(err) != failure.CodeUnconfirmed || failure.Reason(err) != tc.reason) {
						t.Fatalf("export: %v, want %q", err, tc.reason)
					}
				})
			}
		})
	}
}

// fixedReceiver returns a ticket for the basename requested by the driver.
type fixedReceiver struct {
	*receiver
	err error
}

func (r fixedReceiver) ReserveFile(name string, peer netip.Addr) (transfer.Reservation, error) {
	if r.err != nil {
		return nil, r.err
	}
	r.peer = peer
	return reservation{r: r.receiver, file: name}, nil
}

func TestBackupViaFixedFilename(t *testing.T) {
	t.Parallel()
	const name = "running-config.xml"
	target := dev("palo_alto")
	login := []step{send("admin@s1>"), reply("set cli pager off\n", "\r\nadmin@s1>")}
	for _, tc := range []struct {
		name      string
		receiver  transfer.Receiver
		anySource bool
		want      failure.Code
	}{
		{"confirmed", fixedReceiver{receiver: &receiver{t: t, data: "<cfg/>"}}, false, failure.CodeUnset},
		{"dynamic receiver", &receiver{t: t}, false, failure.CodeUnsupported},
		{"unknown peer", fixedReceiver{receiver: &receiver{t: t}}, true, failure.CodeInvalid},
		{"duplicate reservation", fixedReceiver{err: failure.New(failure.CodeBusy, "reserve").Because("reservation_in_use")}, false, failure.CodeBusy},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			script := append([]step{}, login...)
			if tc.want == failure.CodeUnset {
				script = append(script, reply("tftp export configuration to 192.0.2.9 from running-config.xml\n", "\r\nSent 6 bytes in 1 secs\r\nadmin@s1>"))
			}
			d := tftpDialer(t, tc.receiver, append(script, bye(t, "palo_alto")...))
			opErr, closeErr := d.Open(t.Context(), target, func(ctx context.Context, s *connector.Session) error {
				if _, err := s.Export(ctx, driver.Export{Server: "192.0.2.9", File: "other.xml"}); failure.Primary(err) != failure.CodeInvalid {
					t.Fatalf("incompatible fixed destination: %v", err)
				}
				b, err := s.Backup(ctx, connector.BackupOptions{Via: connector.ViaTFTP, AnySource: tc.anySource})
				if err == nil && (b.Text != "<cfg/>" || b.Device == nil || b.Received == nil || b.Received.Peer != target.Mgmt || b.Received.File != name) {
					t.Fatalf("fixed backup: %+v", b)
				}
				return err
			})
			if failure.Primary(opErr) != tc.want || closeErr != nil {
				t.Fatalf("backup: %v, close: %v", opErr, closeErr)
			}
			if tc.name == "dynamic receiver" && failure.Reason(opErr) != "fixed_filename" {
				t.Fatalf("receiver capability check occurred after save: %v", opErr)
			}
		})
	}
}
