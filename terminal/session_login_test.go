package terminal_test

import (
	"errors"
	"strings"
	"testing"
	"testing/synctest"

	"github.com/gatework/expect"
	"github.com/gatework/expect/record"
	"github.com/gatework/net-connector/connectortest"
	"github.com/gatework/net-connector/terminal"
	"github.com/gatework/netops/failure"
	"github.com/gatework/netops/secret"
)

func TestLoginBoundsEntireBanner(t *testing.T) {
	t.Parallel()
	const first = "Welcome\r\nUsername: "
	const second = "admin\r\nPassword: "
	const last = "\r\nActive member\n"
	const banner = first + second + last
	for _, tc := range []struct {
		name  string
		limit int
	}{
		{"exact", len(banner)},
		{"over", len(banner) - 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			stream, _ := connectortest.Start(t,
				connectortest.Send(first),
				connectortest.Reply("admin\n", second),
				connectortest.Reply("s3cret\n", last+"sw1#"))
			g := grammar()
			g.Preparation = nil
			s, err := terminal.New(stream, g, creds(), terminal.Options{Recorder: record.Disabled(), MaxOutput: tc.limit})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = s.Close() })
			err = s.Login(t.Context())
			if tc.limit == len(banner) {
				if err != nil || s.Banner() != banner || s.Prompt() != "sw1#" {
					t.Fatalf("banner %q, prompt %q, err %v", s.Banner(), s.Prompt(), err)
				}
			} else if code(err) != failure.CodeLimit || !errors.Is(err, expect.ErrOutputLimit) || s.Healthy() || s.Banner() != "" {
				t.Fatalf("oversized banner: err %v, healthy %v, bytes %d", err, s.Healthy(), len(s.Banner()))
			}
		})
	}
}

func TestLoginRejectsMultilineCredentialsBeforeSending(t *testing.T) {
	for _, tc := range []struct {
		name   string
		creds  terminal.Credentials
		script []connectortest.Step
	}{
		{"username", terminal.Credentials{Username: "private\nextra"}, []connectortest.Step{connectortest.Send("Username: ")}},
		{"password", terminal.Credentials{Password: secret.New("private\rextra")}, []connectortest.Step{connectortest.Send("Password: ")}},
		{"enable", terminal.Credentials{Enable: secret.New("private\nextra")}, []connectortest.Step{
			connectortest.Send("sw1>"), connectortest.Reply("enable\n", "Password: "),
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				stream, _ := connectortest.Start(t, tc.script...)
				s, err := terminal.New(stream, grammar(), tc.creds, terminal.Options{Recorder: record.Disabled()})
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = s.Close() })
				err = s.Login(t.Context())
				if code(err) != failure.CodeInvalid || strings.Contains(err.Error(), "private") || s.Healthy() {
					t.Fatal("expected an invalid credential, no echoed data and a closed session")
				}
			})
		})
	}
}
