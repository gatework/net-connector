package profiles

import (
	"context"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/gatework/netops/v2/config"
	"github.com/gatework/netops/v2/describe"
	"github.com/gatework/netops/v2/parse"
)

type descriptionSpec struct {
	command string
	syntax  describe.Syntax
	ports   func(ctx context.Context, text string) (map[string]describe.Port, error)
}

// Only platforms with verified write dialogues have a nonempty syntax.
func descriptionSpecs() map[string]descriptionSpec {
	comware := describe.Syntax{Enter: "system-view", Leave: "return", Interface: "interface ", Exit: "quit", Set: "description ", Clear: "undo description"}
	cisco := describe.Syntax{Enter: "configure terminal", Leave: "end", Interface: "interface ", Exit: "exit", Set: "description ", Clear: "no description"}
	hstone := describe.Syntax{Enter: "configure", Leave: "exit", Interface: "interface ", Exit: "exit", Set: "description ", Clear: "no description"}
	return map[string]descriptionSpec{
		"h3c":          {"display current-configuration", comware, tree(Comware)},
		"h3c_wireless": {"display current-configuration", comware, tree(Comware)},
		"huawei":       {"display current-configuration", describe.Syntax{}, tree(Comware)},
		"cisco_ios":    {"show running-config", cisco, tree(Cisco)},
		"cisco_nxos":   {"show running-config", cisco, tree(Cisco)},
		"hillstone":    {"show configuration running", hstone, tree(Cisco)},
		"juniper":      {"show configuration | display set | no-more", describe.Syntax{}, junosSet},
	}
}

// DescriptionPlatforms lists platforms with interface configuration decoders.
func DescriptionPlatforms() []string { return slices.Sorted(maps.Keys(descriptionSpecs())) }

// Description returns the configuration syntax and read commands for platform.
func Description(platform string) (describe.Profile, error) {
	spec, ok := descriptionSpecs()[platform]
	if !ok {
		return describe.Profile{}, describe.ErrUnsupported
	}
	n, ok := Neighbor(platform)
	if !ok {
		return describe.Profile{}, describe.ErrUnsupported
	}
	return describe.Profile{Platform: platform, Neighbors: n, Config: spec.command, Names: Interfaces(), Ports: spec.ports, Syntax: spec.syntax}, nil
}

// tree reads "interface X" sections and their "description" lines.
func tree(dialect func() config.Dialect) func(context.Context, string) (map[string]describe.Port, error) {
	return func(ctx context.Context, text string) (map[string]describe.Port, error) {
		doc, err := config.Parse(ctx, text, dialect(), parse.Limits{})
		if err != nil {
			return nil, err
		}
		ports := map[string]describe.Port{}
		for _, sec := range doc.Sections("interface") {
			name := strings.TrimSpace(strings.TrimPrefix(sec.Text(), "interface"))
			if name == "" {
				continue
			}
			p := describe.Port{Name: name}
			for _, c := range sec.ChildrenWithPrefix("description") {
				desc := strings.TrimSpace(strings.TrimPrefix(c.Text(), "description"))
				if desc == "" || p.Description != "" && p.Description != desc {
					return nil, describe.ErrParse
				}
				p.Description = desc
			}
			k := Interfaces().Key(name)
			if old, dup := ports[k]; dup && old.Description != "" && p.Description != "" && old.Description != p.Description {
				return nil, describe.ErrParse
			}
			if old, dup := ports[k]; dup && p.Description == "" {
				p.Description = old.Description
			}
			ports[k] = p
		}
		return ports, nil
	}
}

var junosLine = regexp.MustCompile(`^set interfaces (\S+)(?: unit (\d+))?(?: (description) (.*)|\s.*)?$`)

// junosSet reads "display set" output. A unit is its own port "ge-0/0/0.0".
func junosSet(_ context.Context, text string) (map[string]describe.Port, error) {
	ports := map[string]describe.Port{}
	for line := range strings.SplitSeq(text, "\n") {
		m := junosLine.FindStringSubmatch(strings.TrimSpace(line))
		if m == nil {
			continue
		}
		name := m[1]
		if m[2] != "" {
			name += "." + m[2]
		}
		p := ports[Interfaces().Key(name)]
		p.Name = name
		if m[3] != "" {
			d, err := unquote(m[4])
			if err != nil || d == "" || p.Description != "" && p.Description != d {
				return nil, describe.ErrParse
			}
			p.Description = d
		}
		ports[Interfaces().Key(name)] = p
	}
	return ports, nil
}

func unquote(s string) (string, error) {
	s = strings.TrimSpace(s)
	if !strings.HasPrefix(s, `"`) {
		return s, nil
	}
	return strconv.Unquote(s)
}
