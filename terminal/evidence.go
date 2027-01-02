package terminal

import (
	"maps"
	"strings"

	"github.com/gatework/netops/v2/secret"
)

// evidenceText is valid only while the dialogue owns the session. Match
// the actual device text, then check the spans of any exported groups.
type evidenceText struct {
	text    string
	secrets []secret.Secret
}

func (s *Session) evidence(text string) evidenceText {
	return evidenceText{text: text, secrets: s.secrets}
}

// overlaps includes groups that capture just part of a protected value.
// A value of length n can overlap [start,end) only within n-1 bytes of it.
func (e evidenceText) overlaps(start, end int) bool {
	for _, v := range e.secrets {
		word := v.Reveal()
		padding := len(word) - 1
		left := max(0, start-padding)
		right := end + min(padding, len(e.text)-end)
		if strings.Contains(e.text[left:right], word) {
			return true
		}
	}
	return false
}

// groups returns all named outputs or none. Clone values so a receipt
// cannot retain the entire unredacted transcript.
func (e evidenceText) groups(sig Signature, indexes []int, base int) (map[string]string, bool) {
	var values map[string]string
	for i, name := range sig.re.SubexpNames() {
		start, end := base+indexes[2*i], base+indexes[2*i+1]
		if name == "" || start == end {
			continue
		}
		if e.overlaps(start, end) {
			return nil, false
		}
		value := e.text[start:end]
		// Alternatives can share a group name. Two participating groups
		// must agree before this match can prove a single value.
		if previous, ok := values[name]; ok {
			if previous != value {
				return nil, false
			}
			continue
		}
		if values == nil {
			values = make(map[string]string)
		}
		values[name] = strings.Clone(value)
	}
	return values, true
}

// success requires a nonempty match. A protected output must not silently
// disappear from the receipt or fall through to a weaker signature.
func (e evidenceText) success(signatures []Signature) (Reason, map[string]string) {
	for i, sig := range signatures {
		if sig.ConsistentLines {
			values, found, ok := e.lineProof(signatures[i:])
			if !ok {
				return "", nil
			}
			if found {
				return sig.Reason, values
			}
			continue
		}
		indexes := sig.re.FindStringSubmatchIndex(e.text)
		if len(indexes) == 0 || indexes[0] == indexes[1] {
			continue
		}
		values, ok := e.groups(sig, indexes, 0)
		if !ok {
			return "", nil
		}
		return sig.Reason, values
	}
	return "", nil
}

// Check repeated acknowledgements without retaining all the matches.
// Keep offsets relative to the original body for protected-span checks.
func (e evidenceText) lineProof(sigs []Signature) (values map[string]string, found, ok bool) {
	for _, sig := range sigs {
		if !sig.ConsistentLines || sig.Reason != sigs[0].Reason {
			continue
		}
		offset := 0
		for line := range strings.Lines(e.text) {
			base := offset
			offset += len(line)
			line = strings.TrimSuffix(line, "\n")
			indexes := sig.re.FindStringSubmatchIndex(line)
			if len(indexes) == 0 || len(line) == 0 {
				continue
			}
			next, safe := e.groups(sig, indexes, base)
			if !safe || found && !maps.Equal(values, next) {
				return nil, false, false
			}
			values, found = next, true
		}
		if !found {
			break
		}
	}
	return values, found, true
}

// Script expectations decide acceptance without publishing groups.
func (e evidenceText) expect(signatures []Signature) Reason {
	for _, sig := range signatures {
		if sig.re.FindString(e.text) != "" {
			return sig.Reason
		}
	}
	return ""
}

// capture takes the first matching signature. Only safe words can be
// substituted into a later command.
func (e evidenceText) capture(signatures []Signature) map[string]string {
	for _, sig := range signatures {
		indexes := sig.re.FindStringSubmatchIndex(e.text)
		if indexes == nil {
			continue
		}
		values, ok := e.groups(sig, indexes, 0)
		if !ok {
			return nil
		}
		for _, value := range values {
			if !SafeWord(value) {
				return nil
			}
		}
		return values
	}
	return nil
}
