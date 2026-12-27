package family

import (
	"regexp"
	"slices"
	"strings"

	"github.com/gatework/net-connector/driver"
	"github.com/gatework/net-connector/terminal"
	"github.com/gatework/netops/v2/device"
)

// Reads declares the operations a platform recognizes as read-only. Exact
// queries and anchored patterns cover CLI dialects without a read verb or
// with a special display pipeline. None of them admits a command prefix.
type Reads struct {
	Verbs   driver.Verbs
	Exact   []string
	Pattern *regexp.Regexp
}

// Platform holds the fixed identity, dialect and read policy of one built-in
// platform. Only its methods are promoted by vendor types. The optional
// configuration reader and detection fingerprint are composed separately.
type Platform struct {
	base    driver.Base
	matcher driver.Matcher
	reads   Reads
}

var (
	_ driver.Driver     = Platform{}
	_ driver.Classifier = Platform{}
	_ driver.ReadOnly   = Platform{}
)

// NewPlatform binds a static matcher tree and read policy to base. Vendor
// expressions are shared read-only, while all slices belong to the platform.
func NewPlatform(base driver.Base, matcher driver.Matcher, reads Reads) Platform {
	reads.Verbs = slices.Clone(reads.Verbs)
	reads.Exact = slices.Clone(reads.Exact)
	return Platform{base: base, matcher: cloneMatcher(matcher), reads: reads}
}

// Platform returns the canonical platform key.
func (p Platform) Platform() string { return p.base.Platform() }

// Grammar returns an independent copy of the terminal dialect.
func (p Platform) Grammar() terminal.Grammar { return p.base.Grammar() }

// Match reports whether the normalized inventory identity matches.
func (p Platform) Match(id device.Identity) bool { return p.matcher.Match(id) }

// ReadOnly checks the platform's read verbs and additional query forms.
func (p Platform) ReadOnly(command string) bool {
	r := p.reads
	if len(r.Exact) > 0 || r.Pattern != nil {
		line := strings.Trim(command, " \t")
		if slices.Contains(r.Exact, line) || r.Pattern != nil && r.Pattern.MatchString(line) {
			return (terminal.Command{Text: command}).Validate() == nil
		}
	}
	return r.Verbs.ReadOnly(command)
}

func cloneMatcher(m driver.Matcher) driver.Matcher {
	m.Any = slices.Clone(m.Any)
	for i, child := range m.Any {
		m.Any[i] = cloneMatcher(child)
	}
	return m
}

// Detection exposes a platform's probe without sharing the underlying
// regular expression with callers.
type Detection struct {
	fingerprint driver.Fingerprint
}

var _ driver.Detector = Detection{}

// Detect binds a probe to a shared, read-only vendor expression.
func Detect(probe string, pattern *regexp.Regexp) Detection {
	return Detection{fingerprint: driver.Fingerprint{Probe: probe, Output: pattern}}
}

// DetectProbe returns the read command that identifies this platform.
func (d Detection) DetectProbe() string { return d.fingerprint.DetectProbe() }

// Detect reports whether the command output identifies this platform.
func (d Detection) Detect(output string) bool { return d.fingerprint.Detect(output) }
