package connector_test

import (
	"context"
	"testing"

	"github.com/gatework/net-connector/connector"
	"github.com/gatework/net-connector/connectortest"
	"github.com/gatework/net-connector/driver"
	"github.com/gatework/net-connector/terminal"
	"github.com/gatework/netops/v2/failure"
)

func TestExportEvidenceBelongsToUpload(t *testing.T) {
	t.Parallel()
	const (
		file    = "flash:/startup.cfg"
		startup = "Next main startup saved-configuration file: " + file + "\r\nTFTP: 19 bytes sent in 1 second(s)."
		sent    = "TFTP: 20 bytes sent in 1 second(s)."
	)
	for _, device := range []struct{ platform, preparation string }{
		{"h3c", "screen-length disable"},
		{"h3c_wireless", "screen-length disable"},
		{"huawei", "screen-length 0 temporary"},
	} {
		for _, tc := range []struct {
			name, source, query, upload string
			want                        failure.Code
			reason                      string
		}{
			{"no upload evidence", "", startup, "", failure.CodeUnconfirmed, string(terminal.ReasonNoEvidence)},
			{"stale count", "", startup, sent, failure.CodeUnset, ""},
			{"explicit source", file, "", sent, failure.CodeUnset, ""},
			{"failed preparation", "", startup + "\r\n%Error opening file (Timed out)", "", failure.CodeRejected, "transfer_timeout"},
		} {
			t.Run(device.platform+"/"+tc.name, func(t *testing.T) {
				t.Parallel()
				prompt := "\r\n<" + dev(device.platform).Name + ">"
				script := []step{send(prompt), reply(device.preparation+"\n", prompt)}
				if tc.source == "" {
					script = append(script, reply("display startup\n", tc.query+prompt))
				}
				if tc.want != failure.CodeRejected {
					script = append(script, reply("tftp 192.0.2.9 put "+file+" core.cfg\n", tc.upload+prompt))
				}
				err := open(t, device.platform, script, func(ctx context.Context, s *connector.Session) error {
					rec, err := s.Export(ctx, driver.Export{Server: "192.0.2.9", File: "core.cfg", Source: tc.source})
					if len(rec.Responses) != len(script)-2 {
						t.Fatalf("responses=%d, err=%v", len(rec.Responses), err)
					}
					if tc.want != failure.CodeUnset {
						if rec.Evidence != "" || len(rec.Values) != 0 {
							t.Errorf("unexpected success evidence: %v, %v", rec.Evidence, rec.Values)
						}
						return err
					}
					last := rec.Responses[len(rec.Responses)-1]
					if rec.Evidence != "file_sent" || rec.Values["bytes"] != "20" || !rec.SentAt.Equal(last.Started) ||
						tc.source == "" && rec.Values["startup"] != file {
						t.Errorf("wrong upload evidence: %v, %v, sent=%v, want %v", rec.Evidence, rec.Values, rec.SentAt, last.Started)
					}
					return err
				})
				if code(err) != tc.want || failure.Reason(err) != tc.reason {
					t.Fatalf("export=%v, want %v %s", err, tc.want, tc.reason)
				}
			})
		}
	}
}

func TestExportRequiresCompleteSuccessLine(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, output string
		want         failure.Code
	}{
		{"completion", "File uploaded successfully.", failure.CodeUnset},
		{"count and rate", "4123 bytes copied in 0.512 secs (8053 bytes/sec)", failure.CodeUnset},
		{"complete", "Copy complete.", failure.CodeUnset},
		{"put", "TFTP put operation was successful.", failure.CodeUnset},
		{"rate", "Transfer success rate: 0%", failure.CodeUnconfirmed},
		{"error", "Transfer completed with errors", failure.CodeRejected},
		{"failure overrides count", "19 bytes copied\r\nFile transfer failed.", failure.CodeRejected},
		{"prefixed failure", "TFTP: Transfer failed\r\nTransfer successful.", failure.CodeRejected},
		{"failure overrides complete", "TFTP put operation failed\r\nCopy complete.", failure.CodeRejected},
		{"copy errors override complete", "19 bytes copied with errors\r\nCopy complete.", failure.CodeRejected},
		{"put suffix", "TFTP put operation was successful only on retry last week", failure.CodeUnconfirmed},
		{"split message", "Transfer\r\ncompleted", failure.CodeUnconfirmed},
		{"misleading count", "19 bytes copied before interruption", failure.CodeUnconfirmed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			const prompt = "\r\nleaf-1# "
			script := []step{send(prompt), reply("terminal length 0\n", prompt), reply("terminal width 511\n", prompt),
				reply("copy running-config tftp://192.0.2.9/leaf.cfg vrf management\n", tc.output+prompt)}
			err := open(t, "cisco_nxos", script, func(ctx context.Context, s *connector.Session) error {
				_, err := s.Export(ctx, driver.Export{Server: "192.0.2.9", File: "leaf.cfg"})
				return err
			})
			if code(err) != tc.want {
				t.Fatalf("export=%v, want %v", err, tc.want)
			}
		})
	}
}

func TestBackupChecksReportedBytes(t *testing.T) {
	t.Parallel()
	const config = "hostname sw1\n!\nend\n"
	for _, tc := range []struct {
		name, report string
		want         failure.Code
	}{
		{"empty upload", "TFTP: 0 bytes sent in 1 second(s).\r\nFile uploaded successfully.", failure.CodeRejected},
		{"empty copy", "0 bytes copied in 0.512 secs\r\nFile transfer completed.", failure.CodeRejected},
		{"empty acknowledgment", "[OK - 0 bytes]", failure.CodeRejected},
		{"counted acknowledgment", "[OK - 19 bytes]\r\nFile transfer completed.", failure.CodeUnset},
		{"matching totals", "[OK - 19 bytes]\r\n19 bytes copied", failure.CodeUnset},
		{"zero padded totals", "[OK - 019 bytes]\r\n19 bytes copied", failure.CodeUnset},
		{"conflicting totals", "[OK - 19 bytes]\r\n20 bytes copied", failure.CodeUnconfirmed},
		{"conflicting repeated totals", "19 bytes copied\r\n19 bytes copied\r\n20 bytes copied", failure.CodeUnconfirmed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			script := iosExport("19")
			script[5] = reply("sw1-1.cfg\n", "\r\n"+tc.report+"\r\nsw1#")
			d := tftpDialer(t, &receiver{t: t, data: config}, script)
			op, closed := d.Open(t.Context(), dev("cisco_ios"), func(ctx context.Context, s *connector.Session) error {
				b, err := s.Backup(ctx, connector.BackupOptions{Via: connector.ViaTFTP})
				if b.Device == nil || len(b.Device.Responses) != 1 {
					t.Fatalf("missing device response: %v", err)
				}
				if tc.want == failure.CodeUnset {
					if b.Device.Values["bytes"] != "19" || b.Received == nil || b.Text != config {
						t.Error("missing successful transfer count or content")
					}
				} else if b.Device.Evidence != "" || b.Received != nil || b.Text != "" {
					t.Error("expected only the failed device response")
				}
				return err
			})
			if code(op) != tc.want || tc.want == failure.CodeRejected && failure.Reason(op) != "transfer_failed" || closed != nil {
				t.Fatalf("backup=%v, close=%v", op, closed)
			}
		})
	}
}

func TestBackupChecksProtocolBeforeReservation(t *testing.T) {
	t.Parallel()
	const alias = "inventory-junos"
	receiver := &delayedUpload{}
	o := options(t, connectortest.NewDialer(t, junos(bye(t, "juniper")...)))
	o.Receiver = receiver
	var err error
	o.Registry, err = o.Registry.WithAliases(map[string]string{alias: "juniper"})
	if err != nil {
		t.Fatal(err)
	}
	o.Observe = func(_ context.Context, e connector.Event) {
		if e.Kind == connector.TransferReserved || e.Op == connector.OpExport {
			t.Errorf("unsupported protocol reached %s %s", e.Op, e.Kind)
		}
	}
	d, err := connector.NewDialer(o)
	if err != nil {
		t.Fatal(err)
	}
	target := dev("juniper")
	target.Platform = alias
	op, closed := d.Open(t.Context(), target, func(ctx context.Context, s *connector.Session) error {
		_, err := s.Backup(ctx, connector.BackupOptions{Via: connector.ViaTFTP})
		return err
	})
	if code(op) != failure.CodeUnsupported || receiver.file != "" || receiver.cancels != 0 || closed != nil {
		t.Fatalf("backup=%v, reserved=%q, cancels=%d, close=%v", op, receiver.file, receiver.cancels, closed)
	}
}
