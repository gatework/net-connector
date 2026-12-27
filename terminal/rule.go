package terminal

import (
	"fmt"
	"slices"

	"github.com/gatework/expect"
	"github.com/gatework/netops/v2/secret"
)

// Secret names a credential a Reply sends.
type Secret uint8

// Credentials a Reply can send.
const (
	NoSecret Secret = iota
	SecretUsername
	SecretPassword
	SecretEnable
)

// Reply is how a Rule answers.
type Reply struct {
	// Value is a per-command secret, such as a remote transfer credential.
	Value secret.Secret `json:"-"`
	// Text is sent followed by the line ending, unless Raw.
	Text string
	// Secret selects a session credential. Set at most one of Text, Secret and Value.
	Secret Secret
	// Raw sends Text without a line ending (single-key answers such as a
	// pager space or FortiGate's "a").
	Raw bool
}

// Answer returns a reply that sends text and a line ending.
func Answer(text string) Reply { return Reply{Text: text} }

// Key returns a reply that sends text without a line ending.
func Key(text string) Reply { return Reply{Text: text, Raw: true} }

// Enter returns a reply that accepts the offered default.
func Enter() Reply { return Reply{} }

// Rule answers one interactive question automatically.
type Rule struct {
	Name    string // stable name recorded in Response.Answered
	Pattern string // regular expression matched at the end of the received text
	Reply   Reply
	Risk    Risk
	// Limit is the number of answers per command; 0 means 1, negative
	// means unlimited (pagers only). Credentials may be sent only once.
	Limit   int
	matcher expect.Pattern
}

// Only command rules may hold a per-command value. Login and pager rules
// have no caller to grant a risk allowance or authorize credentials.
type ruleScope uint8

const (
	commandRule ruleScope = iota
	grammarRule
	loginRule
	pagerRule
)

func (r Rule) validate(scope ruleScope) error {
	reply := r.Reply
	hasValue := !reply.Value.Empty()
	credential := reply.Secret != NoSecret || hasValue
	switch {
	case r.Risk > RiskDisruptive || reply.Secret > SecretEnable:
		return fmt.Errorf("unknown risk or credential")
	case (scope == pagerRule || scope == loginRule) && (r.Risk != RiskRoutine || credential):
		return fmt.Errorf("automatic reply must be routine and cannot send credentials")
	case scope != commandRule && hasValue:
		return fmt.Errorf("secret value requires a command-scoped reply")
	case credential && reply.Text != "" || hasValue && reply.Secret != NoSecret:
		return fmt.Errorf("reply text, secret and value are mutually exclusive")
	case r.Limit < 0 && scope != pagerRule:
		return fmt.Errorf("only pagers allow unlimited replies")
	case credential && r.Limit > 1:
		return fmt.Errorf("credential cannot be sent more than once")
	}
	text := reply.Text
	if hasValue {
		text = reply.Value.Reveal()
	}
	return validateText("reply", text)
}

func compileRules(in []Rule, scope ruleScope) ([]Rule, error) {
	out := slices.Clone(in)
	for i, r := range out {
		if r.Name == "" {
			return nil, fmt.Errorf("terminal: rule %q has no name", r.Pattern)
		}
		if err := r.validate(scope); err != nil {
			return nil, fmt.Errorf("terminal: rule %s: %w", r.Name, err)
		}
		re, err := questionPattern(r.Pattern)
		if err != nil {
			return nil, fmt.Errorf("terminal: rule %s: %w", r.Name, err)
		}
		out[i].matcher = re
	}
	return out, nil
}
