package terminal

import (
	"bytes"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/charmbracelet/x/ansi"
	"github.com/saintfish/chardet"
	"golang.org/x/text/encoding"
	"golang.org/x/text/encoding/htmlindex"
	"golang.org/x/text/encoding/simplifiedchinese"
	"golang.org/x/text/encoding/traditionalchinese"

	"github.com/gatework/netops/secret"
)

// decode returns raw as UTF-8 and the source encoding. Valid UTF-8 is kept
// as is; otherwise the detected Chinese legacy encoding is used when it
// decodes strictly and round-trips, and invalid bytes are replaced last.
func decode(input string) (string, string) {
	if utf8.ValidString(input) {
		return input, "utf-8"
	}
	raw := []byte(input)
	candidates := []struct {
		name string
		enc  encoding.Encoding
	}{
		{name: "gb18030", enc: simplifiedchinese.GB18030},
		{name: "big5", enc: traditionalchinese.Big5},
	}
	if preferBig5(raw) {
		candidates[0], candidates[1] = candidates[1], candidates[0]
	}
	for _, c := range candidates {
		out, err := c.enc.NewDecoder().Bytes(raw)
		if err != nil || !utf8.Valid(out) {
			continue
		}
		if back, err := c.enc.NewEncoder().Bytes(out); err == nil && bytes.Equal(back, raw) {
			return string(out), c.name
		}
	}
	return strings.ToValidUTF8(input, "�"), "invalid"
}

// DetectAll sorts by confidence, but ties depend on goroutine scheduling.
// Only a unique Big5 winner overrides the default GB18030-first order.
func preferBig5(raw []byte) bool {
	matches, err := chardet.NewTextDetector().DetectAll(raw)
	if err != nil || len(matches) == 0 || !strings.EqualFold(matches[0].Charset, "Big5") {
		return false
	}
	return len(matches) == 1 || matches[0].Confidence > matches[1].Confidence
}

// render applies backspaces and carriage returns the way a terminal shows
// them and removes escape sequences. Each returned line is what a screen
// would display.
func render(text string) []string {
	text = strings.ReplaceAll(text, "\x00", "")
	// In valid UTF-8 a standalone C1 escape cannot occur. Avoid copying a
	// whole plain-text configuration through the ANSI state machine.
	if strings.Contains(text, "\x1b") || !utf8.ValidString(text) {
		text = ansi.Strip(text)
	}
	lines := strings.Split(text, "\n")
	for i, l := range lines {
		if i < len(lines)-1 {
			l = strings.TrimSuffix(l, "\r") // CRLF, not a cursor movement
		}
		lines[i] = cook(l)
	}
	return lines
}

// transcript joins rendered output and its closing prompt in one allocation.
func transcript(lines []string, prompt string) string {
	prompt = strings.TrimSpace(strings.Trim(prompt, "\r\n\x00"))
	if prompt == "" {
		return strings.Join(lines, "\n")
	}
	for len(lines) > 0 && lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	if len(lines) == 0 {
		return "\n" + prompt
	}
	size := len(prompt) + len(lines)
	for _, line := range lines {
		size += len(line)
	}
	var b strings.Builder
	b.Grow(size)
	for _, line := range lines {
		b.WriteString(line)
		b.WriteByte('\n')
	}
	b.WriteString(prompt)
	return b.String()
}

// cook renders one line: "\r" returns to column 0 and overwrites, "\b"
// moves back one column, and other control characters (BEL, stray C0
// bytes, DEL) are not displayed.
func cook(line string) string {
	if !strings.ContainsFunc(line, control) {
		return strings.TrimRight(line, " \t")
	}
	var buf []rune
	col := 0
	for _, r := range line {
		switch r {
		case '\r':
			col = 0
		case '\b':
			col = max(col-1, 0)
		case '\t':
			buf, col = put(buf, col, r)
		default:
			if control(r) {
				continue
			}
			buf, col = put(buf, col, r)
		}
	}
	return strings.TrimRight(string(buf), " \t")
}

func put(buf []rune, col int, r rune) ([]rune, int) {
	if col < len(buf) {
		buf[col] = r
	} else {
		buf = append(buf, r)
	}
	return buf, col + 1
}

func control(r rune) bool { return r < 0x20 && r != '\t' || r == 0x7f }

// charsetName names a declared charset for Response.Encoding.
func charsetName(enc encoding.Encoding) string {
	if name, err := htmlindex.Name(enc); err == nil {
		return name
	}
	return "declared"
}

// A device can prefix an echo with its prompt. Arbitrary suffix matches
// would also discard diagnostics that quote the rejected command.
func (s *Session) echoes(line string, cmd Command) bool {
	line, text := strings.TrimSpace(line), strings.TrimSpace(cmd.Text)
	if line == "" {
		return false
	}
	if line == text || cmd.Sensitive && strings.HasPrefix(text, line) {
		return true
	}
	prefix, ok := strings.CutSuffix(line, text)
	if !ok {
		return false
	}
	prefix = strings.TrimSpace(prefix)
	return slices.ContainsFunc(s.prompts, func(p modePrompt) bool { return p.re.MatchString(prefix) })
}

// response renders and classifies the output of cmd.
func (s *Session) response(cmd Command, raw, prompt string) Response {
	text, enc := decode(raw)
	if s.o.Charset != nil {
		enc = charsetName(s.o.Charset)
	}
	lines := render(text)
	if s.c.g.EchoSync && len(lines) > 0 && strings.TrimSpace(lines[0]) == "" {
		lines = lines[1:] // the line ending after the synchronized echo
	}
	resp := Response{Command: cmd.Text, Prompt: s.prompt, Mode: s.mode, Encoding: enc}
	if !cmd.Sensitive {
		resp.Raw = transcript(lines, prompt)
	}
	if len(lines) > 0 && s.echoes(lines[0], cmd) {
		lines = lines[1:]
	}
	return s.c.classifyBody(cmd, resp, lines)
}

// classifyBody owns lines and compacts it in place, keeping issue line
// numbers relative to the filtered body.
func (c *compiled) classifyBody(cmd Command, resp Response, lines []string) Response {
	if cmd.Sensitive {
		resp.Command, resp.Raw = secret.Mask, ""
	}
	resp.Body = lines[:0]
	for _, l := range lines {
		if anyMatch(c.async, l) {
			resp.Notices = append(resp.Notices, Issue{Reason: ReasonAsync, Line: len(resp.Body) + 1})
			continue
		}
		bodyLine := l
		if cmd.Sensitive {
			bodyLine = strings.ReplaceAll(l, cmd.Text, secret.Mask)
		}
		resp.Body = append(resp.Body, bodyLine)
		if sg, ok := matchAny(l, c.errors, cmd.Fail); ok {
			resp.Issues = append(resp.Issues, Issue{Reason: sg.Reason, Line: len(resp.Body)})
		} else if sg, ok := match(c.warnings, l); ok {
			resp.Notices = append(resp.Notices, Issue{Reason: sg.Reason, Line: len(resp.Body)})
		}
	}
	for len(resp.Body) > 0 && strings.TrimSpace(resp.Body[len(resp.Body)-1]) == "" {
		resp.Body = resp.Body[:len(resp.Body)-1]
	}
	clear(lines[len(resp.Body):])
	resp.Body = slices.Clip(resp.Body)
	if len(resp.Issues) > 0 {
		resp.Verdict = Rejected
	}
	return resp
}
