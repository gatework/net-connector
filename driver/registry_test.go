package driver_test

import (
	"errors"
	"slices"
	"testing"

	"github.com/gatework/net-connector/driver"
	"github.com/gatework/net-connector/terminal"
	"github.com/gatework/netops/v2/device"
)

type testPlatform struct {
	driver.Base
	driver.Verbs
}

func (testPlatform) Match(id device.Identity) bool { return id.Vendor == "acme" }

func platform(key string) testPlatform {
	g := terminal.Grammar{Prompts: []terminal.Prompt{{Mode: terminal.ModeUser, Expr: terminal.Host + ">"}}}
	return testPlatform{Base: driver.MustNewBase(key, g), Verbs: driver.Verbs{"show"}}
}

func TestRegistry_OrderAndOwnership(t *testing.T) {
	t.Parallel()
	first, second := platform("specific"), platform("family")
	drivers := []driver.Driver{first, second}
	r, err := driver.NewRegistry(drivers...)
	if err != nil {
		t.Fatal(err)
	}
	drivers[0] = second
	r.Drivers()[0] = second
	r.Platforms()[0] = "replacement"
	if got := r.Platforms(); !slices.Equal(got, []string{"specific", "family"}) {
		t.Fatalf("order changed: %v", got)
	}
	if got, ok := r.Classify(device.Identity{Vendor: "ACME"}); !ok || got != first.Platform() {
		t.Fatalf("first matching platform = %q, %t", got, ok)
	}
	if d, err := r.Lookup("specific"); err != nil || d.Platform() != first.Platform() {
		t.Fatalf("lookup: %v, %v", d, err)
	}
	if _, err := r.Lookup("unknown"); !errors.Is(err, driver.ErrUnsupported) {
		t.Fatalf("unknown platform: %v", err)
	}
	if _, err := driver.NewRegistry(first, first); err == nil {
		t.Fatal("duplicate key accepted")
	}
}

func TestOverride_PreservesCapabilities(t *testing.T) {
	t.Parallel()
	original := platform("test")
	var d driver.Driver = original
	for _, text := range []string{"format brief", "format detail"} {
		var err error
		d, err = driver.Override(d, func(g *terminal.Grammar) { g.Preparation = []string{text} })
		if err != nil {
			t.Fatal(err)
		}
	}
	if got := d.Grammar().Preparation; !slices.Equal(got, []string{"format detail"}) || len(original.Grammar().Preparation) > 0 {
		t.Fatalf("original or override changed: %v", got)
	}
	ro, ok := driver.As[driver.ReadOnly](d)
	if !ok || !ro.ReadOnly("show version") || ro.ReadOnly("save") {
		t.Fatal("lost read-only policy")
	}
	if _, ok := driver.As[driver.Saver](d); ok {
		t.Fatal("override added an unsupported capability")
	}
}

type wrapped struct {
	driver.Driver
	next driver.Driver
}

func (d *wrapped) Unwrap() driver.Driver { return d.next }

// A wrapper need not be comparable. Comparing interface values to find a cycle
// would panic here, even when the wrapper is immutable.
type recursive []driver.Driver

func (d recursive) Platform() string          { return d[0].Platform() }
func (d recursive) Grammar() terminal.Grammar { return d[0].Grammar() }
func (d recursive) Unwrap() driver.Driver     { return d }

func TestInvalidDriverChains(t *testing.T) {
	t.Parallel()
	concrete := platform("test")
	loop := &wrapped{Driver: concrete}
	loop.next = loop
	var missing *testPlatform
	for name, d := range map[string]driver.Driver{
		"nil":            nil,
		"typed nil":      missing,
		"nil wrapped":    &wrapped{Driver: concrete, next: missing},
		"cycle":          loop,
		"non-comparable": recursive{concrete},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			if _, ok := driver.As[driver.ReadOnly](d); ok {
				t.Fatal("invalid driver exposed a capability")
			}
			if _, err := driver.NewRegistry(d); err == nil {
				t.Fatal("invalid driver accepted by registry")
			}
			if _, err := driver.Override(d, func(*terminal.Grammar) {
				t.Fatal("edited an invalid driver")
			}); err == nil {
				t.Fatal("invalid driver accepted by override")
			}
		})
	}
	if _, err := driver.Override(concrete, nil); err == nil {
		t.Fatal("missing editor accepted")
	}
	if _, err := driver.NewRegistry(platform("")); err == nil {
		t.Fatal("missing key accepted")
	}
}

type sharedDriver struct {
	grammar terminal.Grammar
	info    driver.ExportInfo
}

func (sharedDriver) Platform() string                { return "shared" }
func (d sharedDriver) Grammar() terminal.Grammar     { return d.grammar }
func (d sharedDriver) ExportInfo() driver.ExportInfo { return d.info }

func TestOverride_DefensiveCopy(t *testing.T) {
	t.Parallel()
	d := sharedDriver{
		grammar: platform("test").Grammar(),
		info:    driver.ExportInfo{Protocols: []string{"tftp"}},
	}
	custom, err := driver.Override(d, func(g *terminal.Grammar) {
		g.Prompts[0].Expr = "custom>"
	})
	if err != nil {
		t.Fatal(err)
	}
	if d.grammar.Prompts[0].Expr != terminal.Host+">" || custom.Grammar().Prompts[0].Expr != "custom>" {
		t.Fatal("override changed original driver")
	}
	info, ok := driver.ExportDetails(custom)
	if !ok {
		t.Fatal("lost export metadata")
	}
	info.Protocols[0] = "other"
	if d.info.Protocols[0] != "tftp" {
		t.Fatal("shared export metadata")
	}
}

func TestRegistryAliases(t *testing.T) {
	t.Parallel()
	base, err := driver.NewRegistry(platform("primary"))
	if err != nil {
		t.Fatal(err)
	}
	r, err := base.WithAliases(map[string]string{"v2": "primary", "other": "primary"})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(r.Platforms(), []string{"primary", "other", "v2"}) || len(base.Platforms()) != 1 {
		t.Fatal("unstable or mutated catalog")
	}
	d, err := r.Lookup("other")
	if err != nil || d.Platform() != "other" {
		t.Fatal("alias key not retained")
	}
	if _, ok := driver.As[driver.ReadOnly](d); !ok {
		t.Fatal("lost capability")
	}
	for _, aliases := range []map[string]string{{"primary": "primary"}, {"bad": "missing"}, {"": "primary"}, {"a": "primary", "b": "a"}} {
		if _, err := base.WithAliases(aliases); err == nil {
			t.Fatalf("accepted %v", aliases)
		}
	}
}
