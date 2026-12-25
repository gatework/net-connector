package vendors_test

import (
	"testing"

	"github.com/gatework/net-connector/driver"
	"github.com/gatework/net-connector/vendors"
	"github.com/gatework/netops/describe"
	"github.com/gatework/netops/neighbor"
)

func readPolicy(t *testing.T, key string) driver.ReadOnly {
	t.Helper()
	d, err := vendors.Builtin().Lookup(key)
	if err != nil {
		t.Fatal(err)
	}
	policy, ok := driver.As[driver.ReadOnly](d)
	if !ok {
		t.Fatalf("%s has no read-only policy", key)
	}
	return policy
}

func TestProfileReads(t *testing.T) {
	t.Parallel()
	for _, platform := range describe.Platforms() {
		profile, err := describe.Lookup(platform)
		if err != nil {
			t.Fatal(err)
		}
		policy := readPolicy(t, platform)
		for _, command := range profile.Commands() {
			if !policy.ReadOnly(command) {
				t.Errorf("%s rejected description probe %q", platform, command)
			}
		}
	}
	for _, platform := range neighbor.Platforms() {
		probe, ok := neighbor.Lookup(platform)
		if !ok || !readPolicy(t, platform).ReadOnly(probe.Command) {
			t.Errorf("%s rejected neighbor probe %q", platform, probe.Command)
		}
	}
}

func TestPlatformReads(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		key          string
		read, reject []string
	}{
		{
			key:  "juniper",
			read: []string{"show configuration | display set | no-more"},
			reject: []string{
				"show configuration | display set | no-more | save file",
				"show configuration | display set | no-more\n",
				"show configuration | display set file | no-more",
				"show configuration | display set | save file",
				"show configuration | save scp://user@host/file",
				"show configuration | display set || no-more",
			},
		},
		{
			key:    "cisco_ios",
			read:   []string{"show logging | include -[0-3]-", "show ip route vrf staff"},
			reject: []string{"show configuration | display set | no-more", "show logging | tee flash:/log"},
		},
		{
			key: "palo_alto",
			read: []string{"show config-locks", "show commit-locks", "show high-availability state",
				"show rule-hit-count vsys vsys-name vsys1 rule-base security rules all"},
			reject: []string{"request config-lock add", "request commit-lock remove", "configure", "show config diff; commit"},
		},
		{
			key:  "radware",
			read: []string{"/cfg/dump", "/info/sys/general", "/info/l3/route/dump", "/stats/port 1/if", "/stats/sp/allmem"},
			reject: []string{
				"/cfg/ptcfg 192.0.2.9 -tftp", "/info/../cfg/dump", "/stats/clear", "/info/not-a-read",
				"/stats/port 0/if", "/stats/port 1/clear", "/stats/port 1/if; reset", "/cfg/dump\r\n", "/info/sys/general\n",
			},
		},
	} {
		t.Run(tc.key, func(t *testing.T) {
			t.Parallel()
			policy := readPolicy(t, tc.key)
			for _, command := range tc.read {
				if !policy.ReadOnly(command) {
					t.Errorf("rejected read %q", command)
				}
			}
			for _, command := range tc.reject {
				if policy.ReadOnly(command) {
					t.Errorf("allowed %q", command)
				}
			}
		})
	}
}
