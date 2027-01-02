// Package family holds grammar fragments shared by vendor families, named
// after the CLI mechanism they describe rather than a vendor. Each
// function returns fresh values.
package family

import (
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/gatework/net-connector/driver"
	"github.com/gatework/net-connector/terminal"
)

// Login is the common authentication dialogue: in-band username and
// password prompts, refusals, lockouts and a declined password change.
func Login() terminal.Login {
	return terminal.Login{
		Username: []string{`(?i)(?:login|user ?name)\s*:`},
		Password: []string{`(?i)password\s*:`},
		Failed: []terminal.Signature{
			terminal.Sig(terminal.ReasonLoginFailed, `(?i)(?:% ?)?(?:login invalid|login incorrect|authentication failed|access denied|bad passwords?|permission denied|incorrect password|username or password (?:is )?(?:wrong|invalid|error))`),
		},
		Locked: []terminal.Signature{
			terminal.Sig(terminal.ReasonLocked, `(?i)(?:user|account) (?:is |has been )?locked|too many (?:authentication )?failures|(?:user|account) (?:is )?blocked`),
		},
		Expired: []terminal.Rule{
			{Name: "decline_password_change", Pattern: `(?i)(?:change (?:the password )?now|modify the password)\?\s*\[Y/N\]:?`, Reply: terminal.Answer("N")},
		},
		Timeout: 30 * time.Second,
	}
}

// Pagers answer the "more" prompts of every family with a space.
func Pagers() []terminal.Rule {
	return []terminal.Rule{
		{Name: "more", Pattern: `(?i)(?:^|[\r\n])[ \t]*(?:\x1b\[[0-9;]*[A-Za-z])*(?:--+ ?More ?--+|---\(more(?: \d+%)?\)---)(?:\x1b\[[0-9;]*[A-Za-z])*`, Reply: terminal.Key(" "), Limit: -1},
		{Name: "press_any_key", Pattern: `(?i)Press any key to continue(?: \(Q to quit\))?`, Reply: terminal.Key(" "), Limit: -1},
	}
}

// Questions are the generic shapes of a question awaiting an answer. They
// all carry an explicit choice or default, so ordinary output that happens
// to end with "?" at a chunk boundary is not mistaken for a question.
func Questions() []string {
	return []string{
		`(?i)\[y(?:es)?/n(?:o)?\]\s*:?`,
		`(?i)\(y(?:es)?/n(?:o)?\)\s*:?`,
		`(?i)\[y\]/n\s*:?`,
		`(?i)\[confirm\]`,
		`\?\s*\[[^\]\r\n]*\]\s*:?`,
		`(?i)(?:press|hit) (?:the )?(?:enter|return) key[^\r\n]*`,
	}
}

// CaretErrors are the rejections of CLIs that point at the bad token with
// "^" (IOS, NX-OS, Comware, VRP, Centec, Hillstone).
func CaretErrors() []terminal.Signature {
	return []terminal.Signature{
		terminal.Sig(terminal.ReasonInvalidInput, `(?i)^\s*%\s*(?:Invalid input detected|Unrecognized command found|Unknown command)`),
		terminal.Sig(terminal.ReasonIncomplete, `(?i)^\s*%\s*Incomplete command`),
		terminal.Sig(terminal.ReasonAmbiguous, `(?i)^\s*%\s*Ambiguous command`),
		terminal.Sig(terminal.ReasonWrongParam, `(?i)^\s*%\s*(?:Wrong parameter|Too many parameters|Invalid parameter)`),
		terminal.Sig(terminal.ReasonInvalidInput, `(?i)^\s*%?\s*Invalid (?:parameter|command) detected`),
		terminal.Sig(terminal.ReasonPermission, `(?i)^\s*%?\s*Permission denied`),
	}
}

// ErrorLines are rejections reported as "Error: ..." (Comware, VRP,
// Hillstone) and semantic "does not exist" errors.
func ErrorLines() []terminal.Signature {
	return []terminal.Signature{
		terminal.Sig(terminal.ReasonNotFound, `(?i)^\s*(?:(?:%\s*|Error:\s*).*\b(?:does not exist|not exist|not found|no such)|(?:The (?:specified |requested )?(?:file|interface|VLAN|object)\b.*\b(?:does not exist|not found)|No such (?:file|interface|VLAN|object)\b))`),
		terminal.Sig(terminal.ReasonBusy, `(?i)^\s*(?:(?:%\s*|Error:\s*).*\b(?:is busy|try again later)|(?:The )?system is busy\b|Try again later\b)`),
		terminal.Sig(terminal.ReasonCommandFailed, `(?i)^\s*Error:`),
	}
}

// Warnings are notices that do not reject the command.
func Warnings() []terminal.Signature {
	return []terminal.Signature{
		terminal.Sig(terminal.ReasonWarning, `(?i)^\s*(?:%\s*)?Warning:`),
		terminal.Sig(terminal.ReasonWarning, `(?i)^\s*Info:`),
	}
}

// AsyncLogs match log messages a device pushes to the terminal.
func AsyncLogs() []string {
	return []string{
		// IOS / NX-OS: "*Nov 19 08:00:01.123: %LINK-3-UPDOWN:" or "2026 Nov 19 08:00:01 sw %ETH..."
		`^\*?(?:\d{4} )?[A-Z][a-z]{2}\s+\d+ (?:\d{4} )?[\d:.]+(?: \S+)?: ?%[\w-]+-\d+-[\w-]+:`,
		// Comware / VRP: "%Nov 19 08:00:01:123 2026 sw IFNET/3/PHY_UPDOWN:" and "%%10IFNET/3/..."
		`^%%?\d*[A-Z][a-z]{2}\s+\d+ [\d:.]+ \d{4} \S+ \S+/\d+/\S+`,
		`^\s*%%\d+\w+/\d+/\w+`,
		`^\s*#[A-Z][a-z]{2}\s+\d+ [\d:.]+ \d{4} \S+ \S+/\d+/\S+`,
	}
}

// Comware prompts: <host> user view, [host] system view, [host-xxx] sub
// views. VRP marks pending changes with "~" or "*" ahead of the hostname.
func Comware() []terminal.Prompt {
	return []terminal.Prompt{
		{Mode: terminal.ModeUser, Expr: `<(?P<pending>[~*]?)` + terminal.Host + `>`},
		{Mode: terminal.ModeConfigSub, Expr: `\[(?P<pending>[~*]?)` + terminal.Host + `-[^\]\r\n]+\]`},
		{Mode: terminal.ModeConfig, Expr: `\[(?P<pending>[~*]?)` + terminal.Host + `\]`},
	}
}

// IOS prompts: host>, host#, host(config)#, host(config-if)#.
func IOS() []terminal.Prompt {
	return []terminal.Prompt{
		{Mode: terminal.ModeConfigSub, Expr: terminal.Host + `\(config-[^)\r\n]+\)#`},
		{Mode: terminal.ModeConfig, Expr: terminal.Host + `\(config\)#`},
		{Mode: terminal.ModePrivileged, Expr: terminal.Host + `#`},
		{Mode: terminal.ModeUser, Expr: terminal.Host + `>`},
	}
}

// Enable is the IOS-style privilege escalation.
func Enable() *terminal.Privilege {
	return &terminal.Privilege{
		Command: "enable", From: terminal.ModeUser,
		Password: []string{`(?i)password\s*:`},
		Failed:   []terminal.Signature{terminal.Sig(terminal.ReasonEnableFailed, `(?i)%\s*(?:Access denied|Bad secrets|Error in authentication)`)},
	}
}

// Grammar returns a grammar with the common login, pagers, questions,
// warnings and asynchronous logs.
func Grammar(prompts []terminal.Prompt, errors []terminal.Signature) terminal.Grammar {
	return terminal.Grammar{
		Login:     Login(),
		Prompts:   prompts,
		Pager:     Pagers(),
		Errors:    errors,
		Warnings:  Warnings(),
		Async:     AsyncLogs(),
		Questions: Questions(),
	}
}

// Command returns a command with a timeout.
func Command(text string, timeout time.Duration) terminal.Command {
	return terminal.Command{Text: text, Timeout: timeout}
}

// Token reports whether s is safe to place in a command as one word: a
// server address, file name, VRF or interface.
func Token(s string) bool { return terminal.SafeWord(s) }

// ValidateExport checks the transfer deadline and words embedded in the command.
func ValidateExport(export driver.Export, extra ...string) error {
	if export.Timeout < 0 {
		return fmt.Errorf("negative export timeout")
	}
	if !Token(export.Server) || !Token(export.File) {
		return fmt.Errorf("%w: export server and file must be single safe words", driver.ErrUnsupported)
	}
	for _, e := range extra {
		if e != "" && !Token(e) {
			return fmt.Errorf("%w: export option %q", driver.ErrUnsupported, e)
		}
	}
	return nil
}

// Clean trims leading and trailing blank lines and drops lines matching
// any of drop, returning the configuration text.
func Clean(body []string, drop ...*regexp.Regexp) string {
	out := make([]string, 0, len(body))
	for _, l := range body {
		if slices.ContainsFunc(drop, func(re *regexp.Regexp) bool { return re.MatchString(l) }) {
			continue
		}
		out = append(out, l)
	}
	for len(out) > 0 && strings.TrimSpace(out[0]) == "" {
		out = out[1:]
	}
	for len(out) > 0 && strings.TrimSpace(out[len(out)-1]) == "" {
		out = out[:len(out)-1]
	}
	return strings.Join(out, "\n")
}

// UploadFile accepts proof only from the upload command. An earlier query
// can report past transfers, but a failure there must still stop the procedure.
func UploadFile(preparation []terminal.Command, upload terminal.Command) terminal.Procedure {
	return terminal.Procedure{
		Name:     "export",
		Steps:    append(preparation, upload),
		Evidence: map[int]terminal.StepEvidence{len(preparation): {Success: FileSent()}},
		Failure:  FileFailed(),
	}
}

const (
	transferLine = `(?im)^[ \t]*(?:TFTP:[ \t]*)?`
	countUnits   = `[ \t]+bytes?[ \t]+(?:sent|copied)`
	byteCount    = `0*(?P<bytes>[1-9][0-9]*)`
	elapsed      = `[ \t]+in[ \t]+[0-9]+(?:\.[0-9]+)?[ \t]+sec(?:ond)?(?:s|\(s\))?`
)

// UploadProof binds repeated reports of the same upload to one result.
func UploadProof(pattern string) terminal.Signature {
	return terminal.Signature{Reason: "file_sent", Pattern: pattern, ConsistentLines: true}
}

// SentBytes recognizes the "Sent N bytes" status used by PAN-OS and CNOS.
func SentBytes(requireTime bool) terminal.Signature {
	duration := elapsed
	if !requireTime {
		duration = `(?:` + elapsed + `)?`
	}
	return UploadProof(`(?i)^[ \t]*Sent[ \t]+` + byteCount + `[ \t]+bytes` + duration + `\.?[ \t]*$`)
}

// FileSent requires a complete status line. Devices may also report elapsed
// time and the transfer rate after the byte count.
func FileSent() []terminal.Signature {
	const (
		duration = `(?:` + elapsed + `)?`
		rate     = `(?:[ \t]+\([0-9]+(?:\.[0-9]+)?[ \t]+bytes?/sec\))?`
		action   = `(?:File[ \t]+)?(?:transfer(?:red)?|upload(?:ed|ing the file)?)(?:[ \t]+(?:is|was|the file))?`
		success  = `[ \t]+(?:success(?:ful(?:ly)?)?|succeeded|completed?)`
		end      = `[.!]?[ \t]*$`
	)
	return []terminal.Signature{
		UploadProof(transferLine + byteCount + countUnits + duration + rate + end),
		terminal.Sig("file_sent", `(?im)^[ \t]*`+action+success+end),
	}
}

// procedureDiagnostic matches a diagnostic at its line start or as the reason
// on an explicit device error line (for example, "%Error opening ...").
const procedureDiagnostic = `(?im)^[ \t]*(?:(?:%[ \t]*)?(?:error\b|failed:)[^\r\n]*?|%[ \t]*|TFTP:[ \t]*)?`

// FileFailed is the generic evidence of a failed upload.
func FileFailed() []terminal.Signature {
	return []terminal.Signature{
		terminal.Sig("transfer_timeout", procedureDiagnostic+`(?:timed? ?out|timeout was reached|no response from)\b`),
		terminal.Sig("transfer_refused", procedureDiagnostic+`(?:connection refused|can'?t connect|failed to connect|unreachable)\b`),
		terminal.Sig("file_missing", procedureDiagnostic+`(?:no such file|file (?:does )?not exist)\b`),
		terminal.Sig("transfer_failed", transferLine+`(?:%[ \t]*Error\b|Error:|failed to (?:put|upload|send)\b)`),
		terminal.Sig("transfer_failed", transferLine+`(?:file )?(?:transfer|upload|copy) (?:failed|completed? with errors?)\b`),
		terminal.Sig("transfer_failed", transferLine+`(?:0+`+countUnits+`|Sent[ \t]+0+[ \t]+bytes?)\b`),
		terminal.Sig("transfer_failed", transferLine+`(?:[0-9]+`+countUnits+`|Sent[ \t]+[0-9]+[ \t]+bytes?)[ \t]+with[ \t]+errors?\b`),
	}
}

// SaveFailed is the generic evidence of a failed save.
func SaveFailed() []terminal.Signature {
	return []terminal.Signature{
		terminal.Sig("flash_full", procedureDiagnostic+`(?:(?:insufficient|not enough) (?:flash|space|memory)|no space left)\b`),
		terminal.Sig("filesystem_busy", procedureDiagnostic+`(?:file ?system is busy|(?:the )?(?:file|configuration) is being (?:saved|written))\b`),
		terminal.Sig("save_failed", procedureDiagnostic+`(?:(?:save|saving|write) (?:configuration )?(?:failed|error)|failed to save)\b`),
	}
}

// ConfigRead describes a platform that prints its configuration in one command.
type ConfigRead struct {
	command terminal.Command
	drop    []*regexp.Regexp
	trailer *regexp.Regexp
}

var _ driver.ConfigReader = ConfigRead{}

// Read defines a five-minute configuration query. An empty trailer means the
// platform has no known closing line. Vendor expressions are shared read-only.
func Read(command, trailer string, drop ...*regexp.Regexp) ConfigRead {
	return ReadCommand(Command(command, 5*time.Minute), trailer, drop...)
}

// ReadCommand defines a query with its own timeout and interaction rules.
func ReadCommand(cmd terminal.Command, trailer string, drop ...*regexp.Regexp) ConfigRead {
	c := ConfigRead{command: cmd.Clone(), drop: slices.Clone(drop)}
	if trailer != "" {
		c.trailer = regexp.MustCompile(trailer)
	}
	return c
}

// ConfigSteps returns a copy of the one read command.
func (c ConfigRead) ConfigSteps() []terminal.Command { return []terminal.Command{c.command.Clone()} }

// CleanConfig returns the body of the read command without dropped lines.
func (c ConfigRead) CleanConfig(rs []terminal.Response) (string, error) {
	if len(rs) != 1 {
		return "", fmt.Errorf("%w: configuration read has %d responses", driver.ErrUnsupported, len(rs))
	}
	text := Clean(rs[0].Body, c.drop...)
	if text == "" {
		return "", fmt.Errorf("%w: empty configuration", driver.ErrIncomplete)
	}
	if c.trailer != nil {
		last := text[strings.LastIndexByte(text, '\n')+1:]
		if !c.trailer.MatchString(strings.TrimSpace(last)) {
			return "", fmt.Errorf("%w: configuration without its closing line", driver.ErrIncomplete)
		}
	}
	return text, nil
}

// Closing lines with corpus evidence (2026-10-14 backups: 857 Comware,
// 20 StoneOS, 8 Alteon) or a documented IOS format.
const (
	TrailerComware = `^return$`
	TrailerIOS     = `^end$`
	TrailerStoneOS = `(?i)^end$`
	TrailerAlteon  = `^script end\b`
)

// StartupCapture reads the file a Comware or VRP device boots from out of
// "display startup", preferring the next startup file. "NULL" never
// matches: a file name has an extension.
func StartupCapture() []terminal.Signature {
	const file = `(?P<startup>\S+\.(?:cfg|zip))\s*$`
	return []terminal.Signature{
		terminal.Sig("startup_file", `(?mi)^\s*Next (?:main )?startup saved-configuration file:\s*`+file),
		terminal.Sig("startup_file", `(?mi)^\s*(?:Current )?startup saved-configuration file:\s*`+file),
	}
}
