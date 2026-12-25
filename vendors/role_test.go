package vendors_test

import (
	"testing"

	"github.com/gatework/net-connector/driver"
	"github.com/gatework/net-connector/terminal"
	"github.com/gatework/net-connector/vendors"
)

func TestPromptInspector(t *testing.T) {
	t.Parallel()
	for _, d := range vendors.Builtin().Drivers() {
		wrapped, err := driver.Override(d, func(g *terminal.Grammar) { g.Preparation = nil })
		if err != nil {
			t.Fatal(err)
		}
		want := d.Platform() == "palo_alto" || d.Platform() == "hillstone"
		if has[driver.PromptInspector](wrapped) != want {
			t.Errorf("%s prompt inspection = %t, want %t", d.Platform(), !want, want)
		}
	}
}

func TestPromptInspector_State(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, platform, prompt, role string
		writable                     bool
	}{
		{"PAN active", "palo_alto", "user@fw(active)> ", "active", true},
		{"PAN primary", "palo_alto", "user@fw(active-primary)#", "active-primary", true},
		{"PAN secondary", "palo_alto", "user@fw(active-secondary)>", "active-secondary", true},
		{"PAN passive", "palo_alto", "user@fw(PASSIVE)> ", "passive", false},
		{"PAN suspended", "palo_alto", "user@fw(suspended)#", "suspended", false},
		{"PAN unknown", "palo_alto", "user@fw(private device text)>", "unknown", false},
		{"PAN empty", "palo_alto", "user@fw()>", "unknown", false},
		{"PAN missing", "palo_alto", "user@fw>", "", false},
		{"Stone master", "hillstone", "fw(M)#", "master", true},
		{"Stone backup", "hillstone", "fw(B)(config)# ", "backup", false},
		{"Stone fault", "hillstone", "fw(F)(config-if)#", "fault", false},
		{"Stone user", "hillstone", "fw(B)>", "backup", false},
		{"Stone unknown", "hillstone", "fw(X)(config)#", "unknown", false},
		{"Stone empty", "hillstone", "fw()#", "unknown", false},
		{"Stone unknown user", "hillstone", "fw(config)>", "unknown", false},
		{"Stone missing", "hillstone", "fw#", "", false},
		{"Stone config", "hillstone", "fw(config)#", "", false},
		{"Stone config sub", "hillstone", "fw(config-if)#", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			d, err := vendors.Builtin().Lookup(tc.platform)
			if err != nil {
				t.Fatal(err)
			}
			login, initial := driver.As[driver.LoginInspector](d)
			prompt, dynamic := driver.As[driver.PromptInspector](d)
			if !initial || !dynamic {
				t.Fatal("missing HA inspector")
			}
			want := driver.LoginState{Role: tc.role, Writable: tc.writable}
			if got, observed := prompt.InspectPrompt(tc.prompt); observed != (tc.role != "") || got != want {
				t.Errorf("InspectPrompt = %+v, %t", got, observed)
			}
			if tc.role == "" {
				want.Writable = true
			}
			if got, err := login.AfterLogin("", tc.prompt); err != nil || got != want {
				t.Errorf("AfterLogin = %+v, %v", got, err)
			}
		})
	}
}

func TestAlteon_LoginBanner(t *testing.T) {
	t.Parallel()
	d, err := vendors.Builtin().Lookup("radware")
	if err != nil {
		t.Fatal(err)
	}
	login, ok := driver.As[driver.LoginInspector](d)
	if !ok {
		t.Fatal("missing banner inspector")
	}
	for banner, want := range map[string]driver.LoginState{
		"HA State: ACTIVE\r\n":                      {Role: "active", Writable: true},
		"HA State: STANDBY\r\n":                     {Role: "standby"},
		"HA State: ACTIVE\r\nHA State: STANDBY\r\n": {Role: "unknown"},
		"HA State:\r\nACTIVE\r\n":                   {Role: "unknown"},
		"HA State: unsupported-device-text\r\n":     {Role: "unknown"},
		"":                                          {Writable: true},
	} {
		if got, err := login.AfterLogin(banner, ">> Main#"); err != nil || got != want {
			t.Errorf("AfterLogin = %+v, %v, want %+v", got, err, want)
		}
	}
}
