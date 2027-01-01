package terminal

import (
	"fmt"
	"iter"
	"maps"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// Command is one line sent to the device.
type Command struct {
	Text string
	// Sensitive commands stop recording before the write. Public responses
	// omit all body text and retain the verdict and write receipt.
	Sensitive bool
	// Rules answer questions specific to this command, before the
	// grammar's rules.
	Rules []Rule
	// Allow is the highest risk this command may answer.
	Allow Risk
	// Mode is the mode the command needs; the session enters it first.
	Mode Mode
	// RequireMode checks the current mode without navigating. Use it when
	// leaving and re-entering a mode would lose a lock or candidate.
	RequireMode Mode
	// ExpectMode checks the prompt after a successful command.
	ExpectMode Mode
	// Timeout bounds the whole command; zero uses the session default.
	Timeout time.Duration
	// MaxOutput optionally tightens the session output limit for this response.
	MaxOutput int64
	// Idle bounds the silence between two chunks of output; zero means
	// no separate bound.
	Idle time.Duration
	// Fail are line signatures that reject this command, in addition to
	// the grammar's Errors (never instead of them).
	Fail []Signature
	// Capture, in a Procedure step, are signatures tried in order against
	// the step's body; the named groups of the first that matches become
	// Receipt.Values and replace "{name}" in the text of later steps.
	// Captured values must be single safe words (see SafeWord). No match
	// fails the procedure as unconfirmed.
	Capture []Signature
}

// Clone returns a command whose rules and signatures can be edited independently.
func (c Command) Clone() Command {
	c.Rules = slices.Clone(c.Rules)
	c.Fail = slices.Clone(c.Fail)
	c.Capture = slices.Clone(c.Capture)
	return c
}

// Validate checks the command line and its interaction and failure patterns.
func (c Command) Validate() error {
	_, err := c.compile()
	return err
}

// compile returns a private copy for one execution. A caller may reuse or
// edit the original patterns after the call.
func (c Command) compile() (Command, error) {
	if c.Timeout < 0 || c.Idle < 0 {
		return Command{}, fmt.Errorf("terminal: negative command duration")
	}
	if c.MaxOutput < 0 {
		return Command{}, fmt.Errorf("terminal: negative response limit")
	}
	if err := validateLine(c.Text); err != nil {
		return Command{}, err
	}
	if c.RequireMode != ModeAny && c.Mode != ModeAny && c.RequireMode != c.Mode {
		return Command{}, fmt.Errorf("terminal: conflicting mode requirements")
	}
	if c.Allow > RiskDisruptive {
		return Command{}, fmt.Errorf("terminal: unknown risk allowance")
	}
	var err error
	if c.Rules, err = compileRules(c.Rules, commandRule); err != nil {
		return Command{}, err
	}
	if c.Fail, err = compileSigs(c.Fail); err != nil {
		return Command{}, err
	}
	return c, nil
}

func validateLine(text string) error {
	if strings.TrimSpace(text) == "" {
		return fmt.Errorf("terminal: empty command")
	}
	return validateText("command", text)
}

// Enter and a pager space are valid replies, even though neither is a command.
func validateText(kind, text string) error {
	switch {
	case !utf8.ValidString(text):
		return fmt.Errorf("terminal: %s is not UTF-8", kind)
	case strings.ContainsFunc(text, func(r rune) bool { return r != '\t' && unicode.IsControl(r) }):
		return fmt.Errorf("terminal: %s contains control characters", kind)
	}
	return nil
}

// Verdict is the device's answer to a command.
type Verdict uint8

// Verdicts.
const (
	Accepted Verdict = iota
	Rejected
	// Unanswered means the command entered the transport but its verdict is unknown.
	Unanswered
)

func (v Verdict) String() string {
	switch v {
	case Accepted:
		return "accepted"
	case Rejected:
		return "rejected"
	case Unanswered:
		return "unanswered"
	}
	return "unknown"
}

// WriteReceipt describes the initial command line, excluding any pager or
// confirmation replies. Started is the local time immediately before the write.
type WriteReceipt struct {
	Started time.Time `json:"write_started,omitzero"`
	Written int       `json:"written"` // wire bytes the transport accepted, including the line ending
	Sent    bool      `json:"sent"`    // the complete write returned successfully
}

// CommandError reports a failure after a command entered the transport.
// Even zero accepted bytes on a failed write leave the outcome uncertain.
type CommandError struct {
	WriteReceipt
	Cause error `json:"-"`
}

func (e *CommandError) Error() string {
	return fmt.Sprintf("terminal: command unanswered (written=%d, sent=%t)", e.Written, e.Sent)
}

// Unwrap preserves the classified failure and its underlying cause.
func (e *CommandError) Unwrap() error { return e.Cause }

// Issue is a response line a signature recognized. Line is 1-based within
// Response.Body.
type Issue struct {
	Reason Reason `json:"reason"`
	Line   int    `json:"line"`
}

// Response is the device's answer to one command.
type Response struct {
	WriteReceipt
	Command string `json:"command"`
	// Raw is the whole exchange as a screen shows it: the echo, the
	// answer and the closing prompt, decoded to UTF-8 with control
	// sequences rendered. It is empty for sensitive commands.
	Raw string `json:"-"`
	// Body is the answer without echo, prompt, pager and asynchronous log
	// lines.
	Body []string `json:"-"`
	// Prompt is the prompt the device returned to, and Mode its mode.
	Prompt string `json:"prompt"`
	Mode   Mode   `json:"mode"`
	// Verdict and Issues tell whether an error signature matched.
	Verdict Verdict `json:"verdict"`
	Issues  []Issue `json:"issues,omitempty"`
	// Notices are warnings and asynchronous log lines.
	Notices []Issue `json:"notices,omitempty"`
	// Answered names the rules that answered questions, in order.
	Answered []string `json:"answered,omitempty"`
	// Encoding is the source encoding of the output ("utf-8", "gb18030").
	Encoding string        `json:"encoding"`
	Duration time.Duration `json:"duration"`
}

// Text returns Body joined by newlines.
func (r Response) Text() string { return strings.Join(r.Body, "\n") }

// OK reports whether a command was accepted. An empty result carries
// no evidence, even though Accepted has the numeric value zero.
func (r Response) OK() bool { return r.Command != "" && r.Verdict == Accepted }

// Reason returns the reason of the first issue, or "".
func (r Response) Reason() Reason {
	if len(r.Issues) == 0 {
		return ""
	}
	return r.Issues[0].Reason
}

var safeWord = regexp.MustCompile(`^[A-Za-z0-9._:/@-]+$`)

// SafeWord reports whether s can be placed in a command as one word: an
// address, file name, VRF or interface, with no spaces or shell syntax.
func SafeWord(s string) bool { return safeWord.MatchString(s) }

// captures holds the values Capture signatures produced in one procedure.
type captures struct {
	names  map[string]bool // every name a step may capture
	values map[string]string
}

func compileCaptures(in []Signature) ([]Signature, error) {
	sigs, err := compileSigs(in)
	if err != nil {
		return nil, err
	}
	for _, sig := range sigs {
		if !slices.ContainsFunc(sig.re.SubexpNames(), func(name string) bool { return name != "" }) {
			return nil, fmt.Errorf("terminal: capture %s needs a named group", sig.Reason)
		}
	}
	return sigs, nil
}

// captureNames enumerates every declared output, including optional
// groups and alternative signatures that do not end up matching.
func captureNames(sigs []Signature) iter.Seq[string] {
	return func(yield func(string) bool) {
		for _, sig := range sigs {
			for _, name := range sig.re.SubexpNames() {
				if name != "" && !yield(name) {
					return
				}
			}
		}
	}
}

func forgetOutputs(vars map[string]string, sigs []Signature) {
	for name := range captureNames(sigs) {
		delete(vars, name)
	}
}

func newCaptures(steps []Command) *captures {
	c := &captures{names: map[string]bool{}, values: map[string]string{}}
	for _, st := range steps {
		for name := range captureNames(st.Capture) {
			c.names[name] = true
		}
	}
	return c
}

// Only declared capture names are placeholders. Keep other braces in
// vendor command text intact.
func validateCaptureOrder(steps []Command) error {
	c := newCaptures(steps)
	if len(c.names) == 0 {
		return nil
	}
	for _, st := range steps {
		if _, err := c.expand(st.Text); err != nil {
			return err
		}
		for name := range captureNames(st.Capture) {
			c.values[name] = "x"
		}
	}
	return nil
}

// expand replaces the captured placeholders in text. A placeholder of a
// name some step captures but none captured yet is an error.
func (c *captures) expand(text string) (string, error) {
	for n := range c.names {
		ph := "{" + n + "}"
		if !strings.Contains(text, ph) {
			continue
		}
		v, ok := c.values[n]
		if !ok {
			return "", fmt.Errorf("terminal: %s used before it is captured", ph)
		}
		text = strings.ReplaceAll(text, ph, v)
	}
	return text, nil
}

// take applies the first matching signature of sigs to body.
func (c *captures) take(sigs []Signature, body string) bool {
	for _, sg := range sigs {
		m := sg.re.FindStringSubmatch(body)
		if m == nil {
			continue
		}
		got := map[string]string{}
		for i, n := range sg.re.SubexpNames() {
			if n == "" || m[i] == "" {
				continue
			}
			if !SafeWord(m[i]) {
				return false
			}
			got[n] = m[i]
		}
		if len(got) == 0 {
			return false
		}
		maps.Copy(c.values, got)
		return true
	}
	return false
}

// Public receipts retain the verdict and the exact write proof. Sensitive
// bodies are available only during in-memory evidence classification.
func (c Command) project(r Response) Response {
	if c.Sensitive {
		r.Body = nil
		r.Raw = ""
		r.Prompt = ""
	}
	return r
}
