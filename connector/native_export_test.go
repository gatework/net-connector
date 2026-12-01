package connector_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/gatework/net-connector/connector"
	"github.com/gatework/net-connector/driver"
	"github.com/gatework/netops/failure"
	"github.com/gatework/netops/secret"
)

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
	for _, tt := range []struct{ platform, prompt, prepare, command, success string }{
		{"centec", "s1#", "terminal length 0", "copy running-config tftp://192.0.2.9/test.cfg", "Sent 120 bytes in 1 second."},
		{"hillstone", "s1#", "terminal length 0", "export configuration startup to tftp server 192.0.2.9 vrouter mgt-vr test.cfg", "Export ok, target file name test.cfg"},
		{"palo_alto", "admin@s1>", "set cli pager off", "tftp export configuration to 192.0.2.9 from running-config.xml", "Sent 120 bytes in 1 secs"},
		{"radware", ">> Main#", "", "/cfg/ptcfg 192.0.2.9 -tftp", "Current config successfully transferred to 192.0.2.9:test.cfg"},
	} {
		t.Run(tt.platform, func(t *testing.T) {
			for _, confirmed := range []bool{true, false} {
				t.Run(map[bool]string{true: "confirmed", false: "prompt_only"}[confirmed], func(t *testing.T) {
					script := []step{send(tt.prompt)}
					if tt.prepare != "" {
						script = append(script, reply(tt.prepare+"\n", "\r\n"+tt.prompt))
					}
					output := ""
					if confirmed {
						output = tt.success + "\r\n"
					}
					script = append(script, reply(tt.command+"\n", "\r\n"+output+tt.prompt))
					err := open(t, tt.platform, script, func(ctx context.Context, s *connector.Session) error {
						_, e := s.Export(ctx, driver.Export{Server: "192.0.2.9", File: "test.cfg"})
						return e
					})
					if confirmed && err != nil || !confirmed && code(err) != failure.CodeUnconfirmed {
						t.Fatalf("%v", err)
					}
				})
			}
		})
	}
}
