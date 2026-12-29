package profiles_test

import (
	"testing"

	"github.com/gatework/net-connector/profiles"
	"github.com/gatework/netops/v2/config"
)

func TestVersionComparison(t *testing.T) {
	t.Parallel()
	ctx := profiles.WithVersionDialects(t.Context())
	for _, tc := range []struct{ platform, line, rule string }{
		{"cisco_nxos", "!Time: ", "cisco-v1"},
		{"h3c_wireless", "!Last configuration was ", "comware-v1"},
		{"unknown", "!Time: ", "raw-v1"},
	} {
		a, rule := config.VersionDigest(ctx, tc.platform, tc.line+"123\nhostname leaf\n")
		b, _ := config.VersionDigest(ctx, tc.platform, tc.line+"456\nhostname leaf\n")
		c, _ := config.VersionDigest(ctx, tc.platform, tc.line+"456\nhostname other\n")
		if rule != tc.rule || (a == b) != (tc.rule != "raw-v1") || b == c {
			t.Fatal(tc.platform, rule, a, b, c)
		}
	}
}
