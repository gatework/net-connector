package profiles

import (
	"regexp"
	"slices"

	"github.com/gatework/netops/v2/config"
)

// Cisco returns the dialect of IOS, IOS-XE and NX-OS running configurations.
func Cisco() config.Dialect { return cloneDialect(cisco) }

var cisco = config.Dialect{
	Name:        "cisco",
	Comments:    []string{"!"},
	Terminators: []string{"end", "exit"},
	Volatile: []*regexp.Regexp{
		regexp.MustCompile(`^Building configuration`),
		regexp.MustCompile(`^Current configuration\s*:`),
		regexp.MustCompile(`^!(Command|Time|Running configuration last done at):`),
		regexp.MustCompile(`^! (Last configuration change|NVRAM config last updated) at`),
		regexp.MustCompile(`^\s*ntp clock-period\s`),
	},
	Sensitive: commonSensitive,
	SensitiveBlocks: []config.SensitiveBlock{{
		Ancestor: regexp.MustCompile(`(?i)^(?:tacacs|radius)(?:-|[ \t]+)server(?:[ \t]|$)`),
		Child:    regexp.MustCompile(`(?i)^key(?:[ \t]|$)`),
	}, {
		// Hide continuations under a flat credential statement as well.
		Ancestor: regexp.MustCompile(`(?i)^(?:tacacs|radius)(?:-|[ \t]+)server\b.*\bkey\b`),
		Child:    regexp.MustCompile(`^`),
	}},
}

// Comware returns the dialect of H3C Comware and Huawei VRP configurations:
// "#" separators, one-space indentation and "return" at the end.
func Comware() config.Dialect { return cloneDialect(comware) }

var comware = config.Dialect{
	Name:        "comware",
	Separators:  []string{"#"},
	Terminators: []string{"return", "quit"},
	Volatile: []*regexp.Regexp{
		regexp.MustCompile(`^!(Software Version|Last configuration was)`),
	},
	Sensitive: commonSensitive,
}

// Mask through the end of the line. A quoted value, spaces or an
// unfamiliar encoding prefix must not leave a credential suffix visible.
// Preserve only the simple trailing SNMP access mode when present.
var commonSensitive = []*regexp.Regexp{
	regexp.MustCompile(`(?i)\b(?:password|secret|passphrase|preshared-key|pre-shared-key|key-string|auth-key|authentication-key)[ \t]+(?:(?:pass-phrase|raw|cipher|simple|hash|encrypted|plain|[056789])[ \t]+){0,2}([^\r\n]+)`),
	regexp.MustCompile(`(?i)\bsnmp-agent[ \t]+community[ \t]+(?:read|write)[ \t]+(?:(?:cipher|simple)[ \t]+)?([^\r\n]+)`),
	regexp.MustCompile(`(?im)\bsnmp-server[ \t]+community[ \t]+([^\r\n]+?)(?:[ \t]+(?:ro|rw))?[ \t]*\r?$`),
	regexp.MustCompile(`(?i)\b(?:tacacs|radius)(?:-|[ \t]+)server\b.*?\bkey[ \t]+(?:\d[ \t]+)?([^\r\n]+)`),
	regexp.MustCompile(`(?i)\bkey[ \t]+(?:cipher|simple)[ \t]+([^\r\n]+)`),
}

// A caller may extend a dialect with vendor-specific rules. Compiled
// programs are shared. Each caller can change matching modes independently.
func cloneDialect(d config.Dialect) config.Dialect {
	d.Comments = slices.Clone(d.Comments)
	d.Separators = slices.Clone(d.Separators)
	d.Terminators = slices.Clone(d.Terminators)
	d.Volatile = slices.Clone(d.Volatile)
	d.Sensitive = slices.Clone(d.Sensitive)
	d.SensitiveBlocks = slices.Clone(d.SensitiveBlocks)
	for i, pattern := range d.Volatile {
		d.Volatile[i] = clonePattern(pattern)
	}
	for i, pattern := range d.Sensitive {
		d.Sensitive[i] = clonePattern(pattern)
	}
	for i, block := range d.SensitiveBlocks {
		d.SensitiveBlocks[i].Ancestor = clonePattern(block.Ancestor)
		d.SensitiveBlocks[i].Child = clonePattern(block.Child)
	}
	return d
}

// Longest and UnmarshalText mutate the expression, even if the slice is private.
func clonePattern(pattern *regexp.Regexp) *regexp.Regexp {
	if pattern == nil {
		return nil
	}
	cloned := *pattern
	return &cloned
}
