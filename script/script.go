// Package script loads operator-written interactive scripts from YAML into
// terminal.Script. Decoding is strict (unknown fields are errors) and the
// result is validated before it is returned: patterns compile, every
// placeholder has a value or an earlier capture, and a disruptive answer
// needs "allow: disruptive" on its step.
//
//	name: rotate-ntp
//	vars: {server: 192.0.2.1}
//	steps:
//	  - send: display ntp-service sessions
//	    max_output: 65536
//	    capture: ['(?m)^\s*\[\d+\]\s*(?P<old>\d+\.\d+\.\d+\.\d+)']
//	  - send: undo ntp-service unicast-server {{.old}}
//	    mode: config
//	    expect_mode: config
//	  - send: ntp-service unicast-server {{.server}}
//	    require_mode: config
//	    expect_mode: config
//	  - send: save force
//	    mode: user
//	    expect: ['successfully']
package script

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"regexp"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/gatework/net-connector/terminal"
)

// File is the YAML form of a script.
type File struct {
	Name  string            `yaml:"name"`
	Vars  map[string]string `yaml:"vars,omitempty"`
	Steps []Step            `yaml:"steps"`
}

// Step is the YAML form of a step.
type Step struct {
	Name        string    `yaml:"name,omitempty"`
	Send        string    `yaml:"send"`
	Sensitive   bool      `yaml:"sensitive,omitempty"`
	Mode        string    `yaml:"mode,omitempty"` // any, user, privileged, config, config_sub or a platform mode
	RequireMode string    `yaml:"require_mode,omitempty"`
	ExpectMode  string    `yaml:"expect_mode,omitempty"`
	Allow       string    `yaml:"allow,omitempty"` // routine (default) or disruptive
	Answers     []Answer  `yaml:"answers,omitempty"`
	Expect      []string  `yaml:"expect,omitempty"`
	Reject      []string  `yaml:"reject,omitempty"`
	Fail        []string  `yaml:"fail,omitempty"`  // lines that reject the step, besides the platform's errors
	Until       []string  `yaml:"until,omitempty"` // ends the step at a question instead of a prompt
	Capture     []string  `yaml:"capture,omitempty"`
	Timeout     Duration  `yaml:"timeout,omitempty"`
	Idle        Duration  `yaml:"idle,omitempty"`
	MaxOutput   ByteLimit `yaml:"max_output,omitempty"`
	Continue    bool      `yaml:"continue,omitempty"`
}

// Answer is the YAML form of a rule.
type Answer struct {
	Name  string `yaml:"name"`
	Match string `yaml:"match"`
	Reply string `yaml:"reply,omitempty"`
	// Key sends Reply without a line ending.
	Key bool `yaml:"key,omitempty"`
	// Secret sends a credential instead of Reply: password or enable.
	Secret string `yaml:"secret,omitempty"`
	Risk   string `yaml:"risk,omitempty"`
	Limit  int    `yaml:"limit,omitempty"`
}

// UnmarshalYAML keeps Limit an int for Go callers while rejecting fractional
// counts before the YAML decoder can round them toward zero.
func (a *Answer) UnmarshalYAML(n *yaml.Node) error {
	var count struct {
		Limit yaml.Node `yaml:"limit"`
	}
	if err := n.Decode(&count); err != nil {
		return err
	}
	if v := &count.Limit; !v.IsZero() && v.ShortTag() != "!!int" {
		return fmt.Errorf("script: line %d: expected an integer reply limit", v.Line)
	}

	// Node.Decode does not inherit Decoder.KnownFields.
	type plain Answer
	var fields struct {
		Value plain                `yaml:",inline"`
		Extra map[string]yaml.Node `yaml:",inline"`
	}
	if err := n.Decode(&fields); err != nil {
		return err
	}
	if len(fields.Extra) != 0 {
		return fmt.Errorf("script: line %d: unknown answer field", n.Line)
	}
	*a = Answer(fields.Value)
	return nil
}

// ByteLimit is a response limit in whole bytes. Zero inherits the session policy.
type ByteLimit int64

// UnmarshalYAML rejects fractions before YAML can truncate them to zero.
func (b *ByteLimit) UnmarshalYAML(n *yaml.Node) error {
	var v int64
	if n.ShortTag() != "!!int" || n.Decode(&v) != nil || v < 0 {
		return fmt.Errorf("script: line %d: expected a non-negative integer byte limit", n.Line)
	}
	*b = ByteLimit(v)
	return nil
}

// Duration is a time.Duration written as "30s".
type Duration time.Duration

// UnmarshalYAML parses a Go duration.
func (d *Duration) UnmarshalYAML(n *yaml.Node) error {
	v, err := time.ParseDuration(n.Value)
	if err != nil || v < 0 {
		return fmt.Errorf("script: line %d: duration %q", n.Line, n.Value)
	}
	*d = Duration(v)
	return nil
}

// MarshalYAML writes the duration.
func (d Duration) MarshalYAML() (any, error) { return time.Duration(d).String(), nil }

// ErrInvalid wraps every decoding and validation failure.
var ErrInvalid = errors.New("script: invalid")

// Decode reads exactly one YAML document and rejects trailing documents.
func Decode(r io.Reader) (terminal.Script, error) {
	dec := yaml.NewDecoder(r)
	dec.KnownFields(true)
	var f File
	if err := dec.Decode(&f); err != nil {
		return terminal.Script{}, fmt.Errorf("%w: %w", ErrInvalid, err)
	}
	var extra yaml.Node
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		if err != nil {
			return terminal.Script{}, fmt.Errorf("%w: %w", ErrInvalid, err)
		}
		return terminal.Script{}, fmt.Errorf("%w: expected a single document", ErrInvalid)
	}
	return f.Script()
}

// Parse decodes data.
func Parse(data []byte) (terminal.Script, error) { return Decode(bytes.NewReader(data)) }

// Load reads a script file.
func Load(path string) (terminal.Script, error) {
	f, err := os.Open(path)
	if err != nil {
		return terminal.Script{}, err
	}
	defer f.Close()
	return Decode(f)
}

// modeName is what a mode name may look like; the platform's grammar
// decides at run time whether it has that mode.
var modeName = regexp.MustCompile(`^[a-z][a-z0-9_]{0,31}$`)

func mode(name string) (terminal.Mode, bool) {
	switch {
	case name == "" || name == "any":
		return terminal.ModeAny, true
	case modeName.MatchString(name):
		return terminal.Mode(name), true
	}
	return terminal.ModeAny, false
}

var risks = map[string]terminal.Risk{"": terminal.RiskRoutine, "routine": terminal.RiskRoutine, "disruptive": terminal.RiskDisruptive}

var secrets = map[string]terminal.Secret{"": terminal.NoSecret, "password": terminal.SecretPassword, "enable": terminal.SecretEnable}

// Script converts and validates f.
func (f File) Script() (terminal.Script, error) {
	sc := terminal.Script{Name: f.Name, Vars: maps.Clone(f.Vars), Steps: make([]terminal.ScriptStep, 0, len(f.Steps))}
	for i, st := range f.Steps {
		ts, err := st.step()
		if err != nil {
			return terminal.Script{}, fmt.Errorf("%w: step %d: %w", ErrInvalid, i+1, err)
		}
		sc.Steps = append(sc.Steps, ts)
	}
	if err := sc.Validate(); err != nil {
		return terminal.Script{}, fmt.Errorf("%w: %w", ErrInvalid, err)
	}
	return sc, nil
}

func (st Step) step() (terminal.ScriptStep, error) {
	enter, ok := mode(st.Mode)
	if !ok {
		return terminal.ScriptStep{}, fmt.Errorf("mode %q", st.Mode)
	}
	require, ok := mode(st.RequireMode)
	if !ok {
		return terminal.ScriptStep{}, fmt.Errorf("require_mode %q", st.RequireMode)
	}
	expect, ok := mode(st.ExpectMode)
	if !ok {
		return terminal.ScriptStep{}, fmt.Errorf("expect_mode %q", st.ExpectMode)
	}
	allow, ok := risks[st.Allow]
	if !ok {
		return terminal.ScriptStep{}, fmt.Errorf("allow %q", st.Allow)
	}
	ts := terminal.ScriptStep{
		Name: st.Name, Send: st.Send, Sensitive: st.Sensitive, Allow: allow,
		Mode: enter, RequireMode: require, ExpectMode: expect,
		Expect: sigs("expected", st.Expect), Reject: sigs("rejected_by_script", st.Reject), Capture: sigs("captured", st.Capture),
		Fail: sigs("failed_by_script", st.Fail), Until: sigs("until", st.Until),
		Timeout: time.Duration(st.Timeout), Idle: time.Duration(st.Idle), MaxOutput: int64(st.MaxOutput), Continue: st.Continue,
	}
	for _, a := range st.Answers {
		risk, ok := risks[a.Risk]
		if !ok {
			return terminal.ScriptStep{}, fmt.Errorf("answer %s: risk %q", a.Name, a.Risk)
		}
		sec, ok := secrets[a.Secret]
		if !ok {
			return terminal.ScriptStep{}, fmt.Errorf("answer %s: secret %q", a.Name, a.Secret)
		}
		ts.Rules = append(ts.Rules, terminal.Rule{
			Name: a.Name, Pattern: a.Match, Risk: risk, Limit: a.Limit,
			Reply: terminal.Reply{Text: a.Reply, Raw: a.Key, Secret: sec},
		})
	}
	return ts, nil
}

func sigs(reason terminal.Reason, patterns []string) []terminal.Signature {
	out := make([]terminal.Signature, len(patterns))
	for i, p := range patterns {
		out[i] = terminal.Sig(reason, p)
	}
	return out
}
