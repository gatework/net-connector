package profiles_test

import (
	"slices"
	"strings"
	"testing"

	"github.com/gatework/net-connector/profiles"
	"github.com/gatework/netops/v2/config"
	"github.com/gatework/netops/v2/parse"
)

const comware = `#
 version 7.1.064, Release 5474
#
 sysname AC1
#
interface Vlan-interface10
 ip address 192.0.2.1 255.255.255.0
#
wlan service-template corp
 preshared-key pass-phrase cipher $c$3$abcdef==
 service-template enable
#
return
`

func TestParse_comware(t *testing.T) {
	t.Parallel()
	doc, err := config.Parse(t.Context(), comware, profiles.Comware(), parse.Limits{})
	if err != nil {
		t.Fatal(err)
	}
	top := []string{}
	for n := range doc.Root().Children() {
		top = append(top, n.Text())
	}
	want := []string{"version 7.1.064, Release 5474", "sysname AC1", "interface Vlan-interface10", "wlan service-template corp"}
	if !slices.Equal(top, want) {
		t.Errorf("top = %q", top)
	}
	if n, ok := doc.Section("wlan service-template corp", "service-template enable"); !ok || n.Line().Number != 11 {
		t.Error("Section lookup")
	}
	masked := strings.Join(doc.Masked(), "\n")
	if strings.Contains(masked, "abcdef") || !strings.Contains(masked, "[REDACTED]") {
		t.Errorf("not masked:\n%s", masked)
	}
}

func TestDigest_ignoresVolatileLines(t *testing.T) {
	t.Parallel()
	a := "!Command: show running-config\n!Time: Mon Jan 1 2026\nhostname sw1\n!\ninterface Eth1/1\n  description up\n"
	b := "!Command: show running-config\n!Time: Tue Jan 2 2026\nhostname sw1\n!\ninterface Eth1/1\n description up\n"
	da, _ := config.Parse(t.Context(), a, profiles.Cisco(), parse.Limits{})
	db, _ := config.Parse(t.Context(), b, profiles.Cisco(), parse.Limits{})
	if da.Digest() != db.Digest() || da.RawDigest() == db.RawDigest() {
		t.Error("volatile lines or indentation width changed the digest")
	}
}

func TestDialectMasksCredentialTail(t *testing.T) {
	t.Parallel()
	for _, dialect := range []config.Dialect{profiles.Cisco(), profiles.Comware()} {
		for _, tc := range []struct{ line, want string }{
			{"username ops password 6 sentinel", "username ops password 6 [REDACTED]"},
			{"enable secret 42 sentinel", "enable secret [REDACTED]"},
			{`password 0 "two words"`, "password 0 [REDACTED]"},
			{`preshared-key pass-phrase cipher 'two words'`, "preshared-key pass-phrase cipher [REDACTED]"},
			{`snmp-agent community read simple "two words"`, "snmp-agent community read simple [REDACTED]"},
			{`snmp-server community "two words" RO`, "snmp-server community [REDACTED] RO"},
			{"snmp-server community example RW", "snmp-server community [REDACTED] RW"},
			{`radius-server key 7 "two words"`, "radius-server key 7 [REDACTED]"},
			{"key cipher two words", "key cipher [REDACTED]"},
			{"description ordinary link", "description ordinary link"},
		} {
			if dialect.Mask(tc.line) != tc.want {
				t.Errorf("%s: mask mismatch for %q", dialect.Name, tc.line)
			}
			doc, err := config.Parse(t.Context(), tc.line+"\n", dialect, parse.Limits{})
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(doc.Masked(), []string{tc.want}) {
				t.Errorf("%s: document mask mismatch for %q", dialect.Name, tc.line)
			}
		}
	}
}

func TestDialectsHaveIndependentRules(t *testing.T) {
	t.Parallel()
	for _, newDialect := range []func() config.Dialect{profiles.Cisco, profiles.Comware} {
		a, b := newDialect(), newDialect()
		if a.Volatile[0] == b.Volatile[0] || a.Sensitive[0] == b.Sensitive[0] {
			t.Fatal("matching modes must be private")
		}
		if len(a.SensitiveBlocks) > 0 && (a.SensitiveBlocks[0].Ancestor == b.SensitiveBlocks[0].Ancestor || a.SensitiveBlocks[0].Child == b.SensitiveBlocks[0].Child) {
			t.Fatal("shared block expressions")
		}
		original := b.Sensitive[0].String()
		if err := a.Sensitive[0].UnmarshalText([]byte("synthetic")); err != nil {
			t.Fatal(err)
		}
		if b.Sensitive[0].String() != original || newDialect().Sensitive[0].String() != original {
			t.Fatal("rule edit escaped dialect")
		}
		clear(a.Terminators)
		clear(a.Comments)
		clear(a.Separators)
		clear(a.Volatile)
		clear(a.Sensitive)
		clear(a.SensitiveBlocks)
		if b.Terminators[0] == "" || b.Volatile[0] == nil || b.Sensitive[0] == nil ||
			(len(b.Comments) != 0 && b.Comments[0] == "") || (len(b.Separators) != 0 && b.Separators[0] == "") ||
			(len(b.SensitiveBlocks) != 0 && b.SensitiveBlocks[0].Ancestor == nil) {
			t.Fatalf("%s shared mutable rule slices", b.Name)
		}
	}
}

func BenchmarkDialects1000Devices(b *testing.B) {
	for name, build := range map[string]func() config.Dialect{"Comware": profiles.Comware, "Cisco": profiles.Cisco} {
		b.Run(name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				for range 1000 {
					if len(build().Sensitive) == 0 {
						b.Fatal("missing mask rules")
					}
				}
			}
		})
	}
}
