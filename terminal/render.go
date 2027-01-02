package terminal

import (
	"bytes"
	"io"
	"math"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/charmbracelet/x/ansi"
	"github.com/saintfish/chardet"
	"golang.org/x/text/encoding"
	"golang.org/x/text/encoding/htmlindex"
	"golang.org/x/text/encoding/simplifiedchinese"
	"golang.org/x/text/encoding/traditionalchinese"
	"golang.org/x/text/transform"

	"github.com/gatework/netops/v2/secret"
)

// decode returns raw as UTF-8 and the source encoding. Valid UTF-8 is kept
// as is; otherwise the detected Chinese legacy encoding is used when it
// decodes strictly and round-trips, and invalid bytes are replaced last.
func decode(input string) (string, string) {
	text, enc, _ := decodeWithin(input, math.MaxInt)
	return text, enc
}

func decodeWithin(input string, limit int) (string, string, error) {
	if len(input) > limit {
		return "", "", outputLimit()
	}
	if utf8.ValidString(input) {
		return input, "utf-8", nil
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
		// Never materialize an unbounded decoded expansion.
		source := transform.NewReader(bytes.NewReader(raw), c.enc.NewDecoder())
		out, err := io.ReadAll(io.LimitReader(source, int64(min(limit, math.MaxInt-1))+1))
		if len(out) > limit {
			// A truncated decode cannot be used to choose an alternative
			// encoding. Never turn overflow into a shorter replacement.
			return "", "", outputLimit()
		}
		if err != nil || !utf8.Valid(out) {
			continue
		}
		if back, err := c.enc.NewEncoder().Bytes(out); err == nil && bytes.Equal(back, raw) {
			return string(out), c.name, nil
		}
	}
	// Match strings.ToValidUTF8: one replacement for each invalid run.
	size := 0
	invalid := false
	for rest := input; len(rest) > 0; {
		r, n := utf8.DecodeRuneInString(rest)
		if r == utf8.RuneError && n == 1 {
			if !invalid {
				size += len("�")
			}
			invalid = true
		} else {
			size += n
			invalid = false
		}
		if size > limit {
			return "", "", outputLimit()
		}
		rest = rest[n:]
	}
	return strings.ToValidUTF8(input, "�"), "invalid", nil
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
func transcript(lines []string, prompt string, limit int) (string, error) {
	prompt = strings.TrimSpace(strings.Trim(prompt, "\r\n\x00"))
	if prompt == "" {
		if bodySize(lines) > limit {
			return "", outputLimit()
		}
		return strings.Join(lines, "\n"), nil
	}
	for len(lines) > 0 && lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	if len(lines) == 0 {
		if len(prompt) >= limit {
			return "", outputLimit()
		}
		return "\n" + prompt, nil
	}
	size := len(prompt) + len(lines)
	for _, line := range lines {
		size += len(line)
	}
	if size > limit {
		return "", outputLimit()
	}
	var b strings.Builder
	b.Grow(size)
	for _, line := range lines {
		b.WriteString(line)
		b.WriteByte('\n')
	}
	b.WriteString(prompt)
	return b.String(), nil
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

// remember extends the session's response projection. Only the dialogue
// owner can register a new value or classify a response.
func (s *Session) remember(v secret.Secret) {
	if v.Empty() || slices.Contains(s.secrets, v) {
		return
	}
	s.secrets = append(s.secrets, v)
	s.redactor = secret.NewRedactor(0, s.secrets...)
}

// commandResult keeps the actual device lines private to the dialogue.
// Only Response may leave the terminal or be stored in a receipt.
type commandResult struct {
	Response
	body []string
}

func (s *Session) response(cmd Command, raw, prompt string) Response {
	r, _, _ := s.boundedResponse(cmd, raw, prompt, math.MaxInt, false)
	return r.Response
}

func (s *Session) boundedResponse(cmd Command, raw, prompt string, limit int, original bool) (commandResult, int, error) {
	text, enc, err := decodeWithin(raw, limit)
	if err != nil {
		return commandResult{}, 0, err
	}
	if s.o.Charset != nil {
		enc = charsetName(s.o.Charset)
	}
	lines := render(text)
	if s.c.g.EchoSync && len(lines) > 0 && strings.TrimSpace(lines[0]) == "" {
		lines = lines[1:]
	}
	resp := Response{Command: cmd.Text, Prompt: s.prompt, Mode: s.mode, Encoding: enc}
	if !cmd.Sensitive {
		resp.Raw, err = transcript(lines, prompt, limit)
		if err != nil {
			return commandResult{}, 0, err
		}
	}
	if len(lines) > 0 && s.echoes(lines[0], cmd) {
		lines = lines[1:]
	}
	// Classification always sees the actual reply. A credential coinciding
	// with an error signature must never turn rejection into acceptance.
	resp = s.c.classifyBody(cmd, resp, lines)
	result := commandResult{Response: cmd.project(resp), body: resp.Body}
	if !original && !cmd.Sensitive {
		result.Raw = s.redactor.Redact(resp.Raw)
		result.Prompt = s.redactor.Redact(resp.Prompt)
		result.Body = s.publicBody(resp.Body)
	}
	size := len(result.Raw)
	if cmd.Sensitive {
		size = max(len(text), bodySize(resp.Body))
	}
	if size > limit {
		return commandResult{}, 0, outputLimit()
	}
	return result, size, nil
}

// Most replies contain no credential. Share their lines and detach the
// public slice only on the first replacement.
func (s *Session) publicBody(lines []string) []string {
	if s.redactor.Empty() {
		return lines
	}
	for i, line := range lines {
		if masked := s.redactor.Redact(line); masked != line {
			out := slices.Clone(lines)
			out[i] = masked
			for j := i + 1; j < len(lines); j++ {
				out[j] = s.redactor.Redact(lines[j])
			}
			return out
		}
	}
	return lines
}

func bodySize(lines []string) int {
	n := max(0, len(lines)-1)
	for _, line := range lines {
		n += len(line)
	}
	return n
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
		resp.Body = append(resp.Body, l)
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
