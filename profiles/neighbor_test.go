package profiles_test

import (
	"encoding/json"
	"errors"
	"os"
	"testing"

	"github.com/google/go-cmp/cmp"

	"github.com/gatework/net-connector/profiles"

	"github.com/gatework/netops/v2/neighbor"
)

// legacy-neighbors.json holds the synthetic one-neighbor outputs of the
// retired net-connector topology package; every probe must reproduce the
// same adjacency.
func TestLegacyFixtures(t *testing.T) {
	t.Parallel()
	body, err := os.ReadFile("testdata/legacy-neighbors.json")
	if err != nil {
		t.Fatal(err)
	}
	var fixtures map[string]string
	if err := json.Unmarshal(body, &fixtures); err != nil {
		t.Fatal(err)
	}
	want := map[string]neighbor.Neighbor{
		"h3c":          {LocalPort: "GE1/0/1", System: "peer", Port: "GE1/0/2", ChassisID: "000f-e25d-ee91", Protocol: neighbor.LLDP},
		"h3c_wireless": {LocalPort: "XGE1/0/1", System: "peer", Port: "Port 12", ChassisID: "000f-e25d-ee91", Protocol: neighbor.LLDP},
		"cisco_ios":    {LocalPort: "GigabitEthernet1/0/1", System: "peer", Port: "GigabitEthernet1/0/2", Protocol: neighbor.CDP},
		"cisco_nxos":   {LocalPort: "Ethernet1/1", System: "peer", Port: "Ethernet1/2", Protocol: neighbor.CDP},
		"hillstone":    {LocalPort: "ethernet0/1", System: "peer", Port: "ethernet0/2", ChassisID: "7425.8ae4.4f4c", Protocol: neighbor.LLDP},
		"huawei":       {LocalPort: "Gigabitethernet 0/1/0", System: "peer", Port: "Gigabitethernet 0/1/1", Protocol: neighbor.LLDP},
		"juniper":      {LocalPort: "ge-0/0/0", System: "peer", Port: "ge-0/0/1", ChassisID: "001122334455", Protocol: neighbor.LLDP},
		"palo_alto":    {LocalPort: "ethernet1/1", System: "peer", Port: "Ethernet1/2", ChassisID: "001122334455", Protocol: neighbor.LLDP},
	}
	for platform, w := range want {
		p, ok := profiles.Neighbor(platform)
		if !ok {
			t.Errorf("%s: no probe", platform)
			continue
		}
		got, err := p.Parse(fixtures[platform])
		if err != nil {
			t.Errorf("%s: %v", platform, err)
			continue
		}
		if diff := cmp.Diff([]neighbor.Neighbor{w}, got); diff != "" {
			t.Errorf("%s (-want +got):\n%s", platform, diff)
		}
	}
}

func TestParseRejectsUnaccountedRecords(t *testing.T) {
	t.Parallel()
	p, _ := profiles.Neighbor("h3c")
	tests := map[string]string{
		"no header":      "GE1/0/1 000f-e25d-ee91 GE1/0/2 peer\n",
		"malformed port": "Local Interface Chassis ID Port ID System Name\nnot-a-port 000f GE1/0/2 peer\n",
		"silent":         "",
	}
	for name, text := range tests {
		if _, err := p.Parse(text); !errors.Is(err, neighbor.ErrParse) {
			t.Errorf("%s: err = %v, want ErrParse", name, err)
		}
	}
	empty := "Local Interface Chassis ID Port ID System Name\n<sw1>\n"
	if got, err := p.Parse(empty); err != nil || len(got) != 0 {
		t.Errorf("empty table: %v %v", got, err)
	}
	ios, _ := profiles.Neighbor("cisco_ios")
	if _, err := ios.Parse("Total cdp entries displayed : 0\n"); err != nil {
		t.Errorf("ios empty: %v", err)
	}
	if _, err := ios.Parse("Device ID: a\nDevice ID: b\nInterface: Gi1/0/1, Port ID (outgoing port): Gi1/0/2\n"); !errors.Is(err, neighbor.ErrParse) {
		t.Errorf("ios half record: %v", err)
	}
}

// A Probe is shared by every device session of a run.
func TestParseConcurrently(t *testing.T) {
	t.Parallel()
	p, _ := profiles.Neighbor("cisco_ios")
	text := "Device ID: peer\nInterface: Gi1/0/1, Port ID (outgoing port): Gi1/0/2\n"
	errs := make(chan error, 16)
	for range cap(errs) {
		go func() {
			_, err := p.Parse(text)
			errs <- err
		}()
	}
	for range cap(errs) {
		if err := <-errs; err != nil {
			t.Error(err)
		}
	}
}

func TestCDPDeclaredTotal(t *testing.T) {
	t.Parallel()
	for _, platform := range []string{"cisco_ios", "cisco_nxos"} {
		p, _ := profiles.Neighbor(platform)
		const row = "Device ID: peer\nInterface: Gi1/0/1, Port ID (outgoing port): Gi1/0/2\n"
		if _, err := p.Parse(row + "Total cdp entries displayed : 1\n"); err != nil {
			t.Fatalf("%s: %v", platform, err)
		}
		for _, total := range []string{"0", "2", "2\r"} {
			if _, err := p.Parse(row + "Total cdp entries displayed : " + total + "\n"); !errors.Is(err, neighbor.ErrParse) {
				t.Fatalf("%s accepted %s", platform, total)
			}
		}
	}
}

func TestLLDPDeclaredEvidence(t *testing.T) {
	t.Parallel()
	const (
		junos    = "Local Interface: ge-0/0/0\nPort ID: ge-0/0/1\nSystem name: peer\n"
		stone    = "peer ethernet0/1 7425.8ae4.4f4c ethernet0/2\nTotal lldp neighbor number: 1.\n"
		panLocal = "Local information:\nLocal interface: ethernet1/1\nNeighbor information:\n"
		pan      = panLocal + "Port ID: Ethernet1/2\nSystem name: peer\n"
		none     = "No LLDP neighbors.\r\n"
	)
	for _, tc := range []struct {
		platform, text string
		want           int // -1 requires ErrParse
	}{
		{"juniper", junos + "Total entries displayed: 1\r\n", 1},
		{"juniper", "Total entries displayed: 0\r\n", 0},
		{"juniper", none, 0},
		{"juniper", junos + none, -1},
		{"juniper", junos + "Total entries displayed: 0\n", -1},
		{"juniper", junos + "Total entries displayed: 2\r\n", -1},
		{"juniper", junos + "Total entries displayed: 1\nTotal entries displayed: 2\n", -1},
		{"juniper", "Port ID: ge-0/0/1\nTotal entries displayed: 0\n", -1},
		{"hillstone", stone, 1},
		{"hillstone", "Total lldp neighbor number: 0.\r\n", 0},
		{"hillstone", stone + "Total lldp neighbor number: 0.\r\n", -1},
		{"hillstone", stone + "Total lldp neighbor number: 2.\n", -1},
		{"palo_alto", none, 0},
		{"palo_alto", panLocal + "admin@fw>\r\n", 0},
		{"palo_alto", panLocal + pan, 1},
		{"palo_alto", pan + none, -1},
		{"palo_alto", "Warning: No LLDP neighbors could be retrieved\n", -1},
		{"palo_alto", "Port ID: Ethernet1/2\n" + none, -1},
	} {
		p, ok := profiles.Neighbor(tc.platform)
		if !ok {
			t.Fatalf("missing %s probe", tc.platform)
		}
		got, err := p.Parse(tc.text)
		if tc.want < 0 {
			if !errors.Is(err, neighbor.ErrParse) {
				t.Errorf("%s accepted conflicting evidence %q: %v", tc.platform, tc.text, err)
			}
		} else if err != nil || len(got) != tc.want {
			t.Errorf("%s %q: got %d neighbors, %v; want %d", tc.platform, tc.text, len(got), err, tc.want)
		}
	}
}
