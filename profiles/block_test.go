package profiles_test

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/gatework/net-connector/profiles"
	"github.com/gatework/netops/v2/config"
	"github.com/gatework/netops/v2/ops"
	"github.com/gatework/netops/v2/parse"
)

func TestCiscoKeyProjection(t *testing.T) {
	t.Parallel()
	for _, syntax := range []string{
		"tacacs server aa\n key 7 TOKEN\n",
		"RaDiUs\tSERVER   auth\n   nested\n     KEY  8 TOKEN\n",
		"tacacs server auth\n key\n  encoding TOKEN\n",
		"tacacs-server key 7 TOKEN\n",
		"tacacs-server key 7 TOKEN\n continuation TOKEN\n",
		"radius server auth key 8 TOKEN\n",
		"radius-server host 192.0.2.9\n key 7 TOKEN\n",
		"radius-server host 192.0.2.1 key custom TOKEN\n",
		"tacacs server auth\n key custom-token TOKEN\n  child TOKEN\n",
	} {
		before := strings.ReplaceAll(syntax, "TOKEN", "LEFT_MARKER")
		after := strings.ReplaceAll(syntax, "TOKEN", "RIGHT_MARKER")
		for _, pair := range [][2]string{{before, after}, {before, before}, {before, ""}, {"", after}} {
			const ordinary = "interface Gi1\n description ordinary\n"
			a, b := pair[0]+ordinary, pair[1]+ordinary
			doc, err := config.Parse(t.Context(), a, profiles.Cisco(), parse.Limits{})
			if err != nil {
				t.Fatal(err)
			}
			shown := strings.Join(doc.Masked(), "\n")
			if strings.Contains(shown, "MARKER") || !strings.Contains(shown, "ordinary") || doc.Content().Text() != a {
				t.Fatal("unsafe projection or private bytes changed")
			}
			result, err := ops.Compare(t.Context(), a, b, "old", "new", profiles.Cisco())
			if err != nil {
				t.Fatal(err)
			}
			encoded, err := json.Marshal(result)
			if err != nil || strings.Contains(string(encoded), "MARKER") || strings.Contains(result.Unified, "MARKER") {
				t.Fatal("comparison exposed a marker")
			}
			if result.Changed != (a != b) || (a != b && (len(result.Changes) == 0 || result.Unified == "")) {
				t.Fatal("projection erased a change")
			}
		}
	}
}

func TestCiscoMaskedContext(t *testing.T) {
	t.Parallel()
	before := "tacacs server aaa\n key 7 KEEP_MARKER\n  note old\n timeout 10\n"
	after := "tacacs server aaa\n key 7 KEEP_MARKER\n  note new\n timeout 20\n"
	result, err := ops.Compare(t.Context(), before, after, "a", "b", profiles.Cisco())
	if err != nil {
		t.Fatal(err)
	}
	b, err := json.Marshal(result)
	if err != nil || strings.Contains(string(b), "KEEP_MARKER") || !strings.Contains(string(b), "timeout 20") || !result.Changed {
		t.Fatal("incorrect ancestor, context, or sibling projection")
	}
}
