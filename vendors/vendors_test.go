package vendors_test

import (
	"cmp"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/gatework/net-connector/driver"
	"github.com/gatework/net-connector/profiles"
	"github.com/gatework/net-connector/terminal"
	"github.com/gatework/net-connector/vendors"
	"github.com/gatework/netops/v2/device"
)

func TestClassify(t *testing.T) {
	t.Parallel()
	r := vendors.Builtin()
	tests := []struct {
		id   device.Identity
		want string
	}{
		{device.Identity{Vendor: "H3C", OS: "Comware", Model: "S6850-56HF"}, "h3c"},
		{device.Identity{Vendor: "H3C", OS: "Comware", Model: "WX5540H"}, "h3c_wireless"},
		{device.Identity{Vendor: "h3c", OS: "comware-wlan"}, "h3c_wireless"},
		{device.Identity{Vendor: "Cisco", OS: "NX-OS", Model: "N9K-C93180YC-EX"}, "cisco_nxos"},
		{device.Identity{Vendor: "cisco", OS: "", Model: "Nexus 9000"}, "cisco_nxos"},
		{device.Identity{Vendor: "Cisco", OS: "IOS-XE", Model: "C9300"}, "cisco_ios"},
		{device.Identity{Vendor: "Huawei", OS: "VRP", Model: "CE6881"}, "huawei"},
		{device.Identity{Vendor: "Juniper", OS: "JunOS", Model: "EX4300"}, "juniper"},
		{device.Identity{Vendor: "Palo Alto Networks", OS: "PAN-OS"}, "palo_alto"},
		{device.Identity{Vendor: "Fortinet", OS: "FortiOS"}, "fortinet"},
		{device.Identity{Vendor: "Hillstone"}, "hillstone"},
		{device.Identity{Vendor: "Radware"}, "radware"},
		{device.Identity{Vendor: "Centec"}, "centec"},
		{device.Identity{Vendor: "Topsec"}, "topsec"},
		{device.Identity{Vendor: "Juniper", OS: "ScreenOS"}, ""},
		{device.Identity{Vendor: "Acme"}, ""},
	}
	for _, tt := range tests {
		got, _ := r.Classify(tt.id)
		if got != tt.want {
			t.Errorf("%+v → %q, want %q", tt.id, got, tt.want)
		}
	}
}

// TestCapabilities pins what each platform declares. Adding a capability
// needs dialogue evidence in this package's tests first.
func TestCapabilities(t *testing.T) {
	t.Parallel()
	want := map[string][]string{
		"h3c_wireless": {"config", "save", "export", "readonly", "detect"},
		"h3c":          {"config", "save", "export", "readonly", "detect"},
		"cisco_nxos":   {"config", "save", "export", "checkpoint", "readonly", "detect"},
		"cisco_ios":    {"config", "save", "export", "readonly", "detect"},
		"radware":      {"config", "export", "login", "readonly"},
		"palo_alto":    {"config", "export", "shared_commit", "login", "readonly", "detect"},
		"huawei":       {"config", "save", "export", "readonly", "detect"},
		"hillstone":    {"config", "save", "export", "login", "readonly", "detect"},
		"centec":       {"config", "save", "export", "readonly", "detect"},
		"topsec":       {"config", "readonly"},
		"fortinet":     {"config", "export", "readonly", "detect"},
		"juniper":      {"config", "export", "commit", "candidate", "readonly", "detect"},
	}
	r := vendors.Builtin()
	for _, key := range r.Platforms() {
		d, _ := r.Lookup(key)
		var got []string
		for _, c := range driver.Capabilities(d) {
			got = append(got, string(c))
		}
		if !slices.Equal(got, want[key]) {
			t.Errorf("%s declares %v, want %v", key, got, want[key])
		}
		if !has[driver.Classifier](d) {
			t.Errorf("%s has no classifier", key)
		}
		if err := d.Grammar().Validate(); err != nil {
			t.Errorf("%s: %v", key, err)
		}
	}
	if len(r.Platforms()) != len(want) {
		t.Errorf("platforms = %v", r.Platforms())
	}
}

func TestExportTimeout(t *testing.T) {
	t.Parallel()
	r := vendors.Builtin()
	for _, platform := range r.Platforms() {
		d, _ := r.Lookup(platform)
		ex, ok := driver.As[driver.Exporter](d)
		if !ok {
			continue
		}
		t.Run(platform, func(t *testing.T) {
			t.Parallel()
			e := driver.Export{Server: "192.0.2.9", File: "core.cfg"}
			var fallback time.Duration
			switch platform {
			case "juniper":
				e.Protocol, e.Username = "scp", "backup"
				fallback = 3 * time.Minute
			case "h3c", "h3c_wireless", "huawei", "cisco_ios", "cisco_nxos":
				fallback = 3 * time.Minute
			case "palo_alto":
				e.File = ""
			}
			for _, timeout := range []time.Duration{-1, 0, time.Second, 5 * time.Minute} {
				e.Timeout = timeout
				p, err := ex.ExportProcedure(e)
				if timeout < 0 {
					if err == nil {
						t.Error("negative export timeout accepted")
					}
					continue
				}
				if err != nil || len(p.Steps) == 0 {
					t.Fatalf("export: %v", err)
				}
				for i, cmd := range p.Steps {
					var want time.Duration
					if i == len(p.Steps)-1 {
						want = cmp.Or(timeout, fallback)
					}
					if cmd.Timeout != want {
						t.Errorf("timeout %v step %d: got %v, want %v", timeout, i+1, cmd.Timeout, want)
					}
				}
			}
		})
	}
}

// TestDetect pins which platform each version banner identifies, in
// registry order, as connector.Dialer.Detect resolves it.
func TestDetect(t *testing.T) {
	t.Parallel()
	samples := map[string]struct{ probe, out string }{
		"h3c_wireless": {"display version", "H3C Comware Software, Version 7.1.064, Release 5435P05\nH3C WX3520H uptime is 0 weeks, 3 days"},
		"h3c":          {"display version", "H3C Comware Software, Version 7.1.070, Release 6728P22\nH3C S6850-56HF uptime is 10 weeks"},
		"huawei":       {"display version", "Huawei Versatile Routing Platform Software\nVRP (R) software, Version 8.180 (CE6850EI V200R005C10SPC800)"},
		"cisco_nxos":   {"show version", "Cisco Nexus Operating System (NX-OS) Software\nTAC support: http://www.cisco.com/tac"},
		"cisco_ios":    {"show version", "Cisco IOS XE Software, Version 17.09.04a\nCisco IOS Software [Cupertino], Catalyst L3 Switch Software"},
		"juniper":      {"show version", "Hostname: mx1\nModel: mx204\nJunos: 21.4R3-S5.4"},
		"palo_alto":    {"show system info", "hostname: fw-1\nmodel: PA-3260\nsw-version: 10.2.9"},
		"hillstone":    {"show version", "Hillstone Networks StoneOS software, Version 5.5"},
		"centec":       {"show version", "Centec Networks (Suzhou) Co., Ltd.\nCNOS Software, V100R005"},
		"fortinet":     {"get system status", "Version: FortiGate-600E v7.2.8,build1639,240313 (GA.M)"},
	}
	r := vendors.Builtin()
	for _, d := range r.Drivers() {
		dt, ok := driver.As[driver.Detector](d)
		if !ok {
			continue
		}
		ro, ok := driver.As[driver.ReadOnly](d)
		if dt.DetectProbe() == "" || !ok || !ro.ReadOnly(dt.DetectProbe()) {
			t.Errorf("%s: probe %q is not a declared read", d.Platform(), dt.DetectProbe())
		}
		if _, ok := samples[d.Platform()]; !ok {
			t.Errorf("%s detects without a sample", d.Platform())
		}
	}
	for want, sm := range samples {
		got := ""
		for _, d := range r.Drivers() {
			if dt, ok := driver.As[driver.Detector](d); ok && dt.DetectProbe() == sm.probe && dt.Detect(sm.out) {
				got = d.Platform()
				break
			}
		}
		if got != want {
			t.Errorf("%s sample detected as %q", want, got)
		}
	}
}

func has[C any](d driver.Driver) bool { _, ok := driver.As[C](d); return ok }

func TestReadOnly(t *testing.T) {
	t.Parallel()
	h3c, _ := vendors.Builtin().Lookup("h3c")
	ro, _ := driver.As[driver.ReadOnly](h3c)
	for cmd, want := range map[string]bool{
		"display interface brief":               true,
		"dis cur | include sysname":             true,
		"display current-configuration > a.cfg": false,
		"display cur | redirect flash:/x":       false,
		"reset saved-configuration":             false,
		"system-view":                           false,
	} {
		if ro.ReadOnly(cmd) != want {
			t.Errorf("%q read-only = %v", cmd, !want)
		}
	}
}

// Every netops facts command must be read-only by the platform's own
// declaration, so collecting facts never sends a write.
func TestFactsCommandsAreReadOnly(t *testing.T) {
	t.Parallel()
	r := vendors.Builtin()
	for _, platform := range profiles.FactsPlatforms() {
		d, err := r.Lookup(platform)
		if err != nil {
			t.Errorf("facts probe for unknown platform %s", platform)
			continue
		}
		ro, ok := driver.As[driver.ReadOnly](d)
		p, _ := profiles.Facts(platform)
		for _, cmd := range p.Commands {
			if !ok || !ro.ReadOnly(cmd) {
				t.Errorf("%s: facts command %q is not read-only", platform, cmd)
			}
		}
	}
}

func TestBuiltin_IndependentData(t *testing.T) {
	t.Parallel()
	for _, d := range vendors.Builtin().Drivers() {
		t.Run(d.Platform(), func(t *testing.T) {
			t.Parallel()
			owned := d.Grammar()
			owned.Prompts[0].Expr = "changed"
			owned.Login.Password[0] = "changed"
			owned.Login.Expired[0].Name = "changed"
			if p := owned.Privilege; p != nil {
				p.Failed[0].Pattern = "changed"
				p.Password[0] = "changed"
			}
			owned.Questions[0] = "changed"
			owned.Pager[0].Limit = 0
			fresh := d.Grammar()
			if fresh.Prompts[0].Expr == "changed" || fresh.Login.Password[0] == "changed" ||
				fresh.Login.Expired[0].Name == "changed" || fresh.Questions[0] == "changed" || fresh.Pager[0].Limit == 0 {
				t.Error("grammar changed through a returned copy")
			}
			if p := fresh.Privilege; p != nil && (p.Failed[0].Pattern == "changed" || p.Password[0] == "changed") {
				t.Error("privilege rules changed through a returned copy")
			}

			reader, ok := driver.As[driver.ConfigReader](d)
			if !ok {
				t.Fatal("missing config reader")
			}
			steps := reader.ConfigSteps()
			cmd := steps[0].Text
			steps[0].Text = "changed"
			if reader.ConfigSteps()[0].Text != cmd {
				t.Error("configuration command changed through a returned copy")
			}
			if info, ok := driver.ExportDetails(d); ok && len(info.Protocols) > 0 {
				first := info.Protocols[0]
				info.Protocols[0] = "changed"
				fresh, _ := driver.ExportDetails(d)
				if fresh.Protocols[0] != first {
					t.Error("export metadata changed through a returned copy")
				}
			}
			overridden, err := driver.Override(d, func(g *terminal.Grammar) { g.Preparation = nil })
			if err != nil || !slices.Equal(driver.Capabilities(d), driver.Capabilities(overridden)) {
				t.Fatalf("override changed capability set: %v", err)
			}
		})
	}
}

func TestBuiltin_ImmutableRegistry(t *testing.T) {
	t.Parallel()
	first, second := vendors.Builtin(), vendors.Builtin()
	want := []string{"h3c_wireless", "h3c", "cisco_nxos", "cisco_ios", "radware", "palo_alto",
		"huawei", "hillstone", "centec", "topsec", "fortinet", "juniper"}
	if first == second {
		t.Fatal("registry can be replaced through a shared pointer")
	}
	*first = driver.Registry{}
	if got := second.Platforms(); !slices.Equal(got, want) {
		t.Fatalf("platform priority changed: %v", got)
	}
	for _, d := range second.Drivers() {
		for _, field := range reflect.VisibleFields(reflect.TypeOf(d)) {
			if field.IsExported() {
				t.Errorf("%s exposes %s", d.Platform(), field.Name)
			}
		}
	}
}
