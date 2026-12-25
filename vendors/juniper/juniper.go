// Package juniper implements the Junos platform.
package juniper

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/gatework/net-connector/driver"
	"github.com/gatework/net-connector/terminal"
	"github.com/gatework/net-connector/vendors/internal/family"
)

type (
	platform   = family.Platform
	configRead = family.ConfigRead
	detection  = family.Detection
)

// Junos is a Junos device.
type Junos struct {
	platform
	configRead
	detection
}

var (
	_ driver.Committer    = Junos{}
	_ driver.Confirmer    = Junos{}
	_ driver.Candidate    = Junos{}
	_ driver.ConfigReader = Junos{}
)

// Grammar is the Junos dialect: "user@host>" operational and
// "user@host#" configuration prompts.
func Grammar() terminal.Grammar {
	g := family.Grammar([]terminal.Prompt{
		{Mode: terminal.ModePrivileged, Expr: `[^\s@]+@` + terminal.Host + `>`},
		{Mode: terminal.ModeConfig, Expr: `[^\s@]+@` + terminal.Host + `#`},
	}, []terminal.Signature{
		terminal.Sig(terminal.ReasonInvalidInput, `(?i)^\s*(?:syntax error|unknown command)`),
		terminal.Sig(terminal.ReasonIncomplete, `(?i)^\s*missing argument`),
		terminal.Sig(terminal.ReasonPermission, `(?i)^\s*permission denied`),
		terminal.Sig(terminal.ReasonCommandFailed, `(?i)^\s*error:`),
	})
	g.Config = terminal.ConfigMode{Enter: "configure exclusive", Leave: "exit configuration-mode"}
	g.Logout = "exit"
	g.Preparation = []string{"set cli screen-length 0", "set cli screen-width 0"}
	g.Rules = []terminal.Rule{
		// Leaving an exclusive candidate discards it; that is the intended
		// cleanup after a failed commit.
		{Name: "discard_uncommitted", Pattern: `(?i)Exit with uncommitted changes\? \[yes,no\] \(yes\)`, Reply: terminal.Answer("yes")},
	}
	g.Questions = append(g.Questions, `(?i)\[yes,no\](?: \((?:yes|no)\))?\s*`)
	return g
}

const configQuery = "show configuration | display set | no-more"

// New returns the Junos platform.
func New() Junos {
	return Junos{
		platform: family.NewPlatform(
			driver.MustNewBase("juniper", Grammar()),
			driver.Matcher{Vendor: regexp.MustCompile(`\bjuniper\b`), OS: regexp.MustCompile(`^junos$`)},
			family.Reads{Verbs: driver.Verbs{"show", "ping", "traceroute"}, Exact: []string{configQuery}},
		),
		configRead: family.Read(configQuery, ""),
		detection:  family.Detect("show version", regexp.MustCompile(`(?m)^Junos:\s|\bJUNOS .*(?:Software|Kernel)`)),
	}
}

const (
	commitTimeout = 5 * time.Minute
	// Entry zero is the active revision. Older entries can retain rollback notices.
	currentEntry = `(?im)^[ \t]*0[ \t]+\d{4}-\d{2}-\d{2}[ \t]+\d{2}:\d{2}:\d{2}[ \t]+\S+[ \t]+by[ \t]+\S+[ \t]+via[ \t]+[\w-]+`
	pendingEntry = currentEntry + `[ \t]+commit confirmed, rollback in [0-9]+[ \t]*(?:mins?|minutes?|secs?|seconds?)[ \t]*$`
)

var (
	commitFailed = terminal.Sig("commit_check_failed", `(?im)^[ \t]*(?:error:[ \t]*)?(?:configuration check-out failed|commit failed)\b`)
	locked       = terminal.Sig("candidate_locked", `(?im)^[ \t]*(?:(?:error|warning):[ \t]*)?configuration database (?:is )?(?:locked|modified)\b`)
	checked      = terminal.Sig("commit_check_ok", `(?im)^[ \t]*configuration check succeeds[ \t]*$`)
)

// CommitProcedure loads and checks an exclusive candidate. A positive Confirm
// starts the device's rollback timer; only ConfirmProcedure confirms it.
func (Junos) CommitProcedure(body []string, o driver.CommitOptions) (terminal.Procedure, error) {
	if len(body) == 0 {
		return terminal.Procedure{}, fmt.Errorf("%w: empty body", driver.ErrUnsupported)
	}
	return buildCommit(body, o, true)
}

func buildCommit(body []string, o driver.CommitOptions, open bool) (terminal.Procedure, error) {
	if o.Confirm < 0 || o.Confirm > 60 {
		return terminal.Procedure{}, fmt.Errorf("%w: commit body or confirm minutes", driver.ErrUnsupported)
	}
	command := "commit"
	success := terminal.Sig("commit_ok", `(?im)^[ \t]*commit complete[ \t]*$`)
	if o.Confirm > 0 {
		command += " confirmed " + strconv.Itoa(o.Confirm)
		success = terminal.Sig("commit_pending", `(?im)^[ \t]*commit confirmed will be automatically rolled back in (?P<minutes>[1-9]\d*) minutes? unless confirmed[ \t]*\n(?:[ \t]*\n)*[ \t]*commit complete[ \t]*$`)
	}
	if o.Comment != "" {
		if strings.ContainsAny(o.Comment, "\"\\") {
			return terminal.Procedure{}, fmt.Errorf("%w: commit comment", driver.ErrUnsupported)
		}
		command += " comment " + strconv.Quote(o.Comment)
	}
	name := "candidate_commit"
	var steps []terminal.Command
	evidence := make(map[int]terminal.StepEvidence)
	if open {
		name = "commit"
		evidence[0] = terminal.StepEvidence{Failure: []terminal.Signature{locked}}
		steps = append(steps, terminal.Command{Text: "configure exclusive", Mode: terminal.ModePrivileged})
	}
	evidence[len(steps)] = terminal.StepEvidence{Success: []terminal.Signature{terminal.Sig("no_commit_pending", currentEntry+`[ \t]*$`)}, Failure: []terminal.Signature{terminal.Sig("commit_already_pending", pendingEntry)}}
	steps = append(steps, terminal.Command{Text: "run show system commit", Mode: terminal.ModeConfig})
	for _, line := range body {
		steps = append(steps, terminal.Command{Text: line, Mode: terminal.ModeConfig})
	}
	check := len(steps)
	steps = append(steps, terminal.Command{Text: "commit check", Timeout: commitTimeout},
		terminal.Command{Text: command, Timeout: commitTimeout}, terminal.Command{Text: "exit configuration-mode"})
	evidence[check] = terminal.StepEvidence{Success: []terminal.Signature{checked}, Failure: []terminal.Signature{commitFailed}}
	evidence[check+1] = terminal.StepEvidence{Success: []terminal.Signature{success}, Failure: []terminal.Signature{commitFailed}}
	return terminal.Procedure{Name: name, Steps: steps, Evidence: evidence}, nil
}

// ConfirmProcedure takes the exclusive configuration lock and verifies the
// newest commit still has a rollback timer. Junos accepts "commit check" to
// confirm it without committing other candidate edits.
func (Junos) ConfirmProcedure() terminal.Procedure {
	return terminal.Procedure{
		Name: "confirm_commit",
		Steps: []terminal.Command{
			{Text: "configure exclusive", Mode: terminal.ModePrivileged},
			{Text: "run show system commit", Mode: terminal.ModeConfig},
			{Text: "commit check", Mode: terminal.ModeConfig, Timeout: commitTimeout},
			{Text: "exit configuration-mode"},
		},
		Evidence: map[int]terminal.StepEvidence{
			0: {Failure: []terminal.Signature{locked}},
			1: {Success: []terminal.Signature{terminal.Sig("commit_pending", pendingEntry)}},
			2: {Success: []terminal.Signature{terminal.Sig("commit_ok", checked.Pattern)}, Failure: []terminal.Signature{commitFailed}},
		},
	}
}

// OpenCandidate enters an exclusive candidate; Junos discards it when the
// session leaves configuration mode.
func (Junos) OpenCandidate() terminal.Procedure {
	return terminal.Procedure{
		Name:    "candidate_open",
		Steps:   []terminal.Command{{Text: "configure exclusive", Mode: terminal.ModePrivileged}},
		Success: []terminal.Signature{terminal.Sig("candidate_open", `(?im)^\s*Entering configuration mode\s*$`)},
		Failure: []terminal.Signature{locked},
	}
}

// LoadCandidate merges lines, one configuration command each.
func (Junos) LoadCandidate(lines []string) []terminal.Command {
	out := make([]terminal.Command, len(lines))
	for i, l := range lines {
		out[i] = terminal.Command{Text: l, Mode: terminal.ModeConfig}
	}
	return out
}

// CommitCandidate checks and commits the open candidate and leaves it.
func (Junos) CommitCandidate(o driver.CommitOptions) (terminal.Procedure, error) {
	return buildCommit(nil, o, false)
}

// DiscardCandidate leaves configuration mode; the grammar's
// discard_uncommitted rule answers the question and Junos drops the
// exclusive candidate.
func (Junos) DiscardCandidate() terminal.Procedure {
	return terminal.Procedure{
		Name:    "candidate_discard",
		Steps:   []terminal.Command{{Text: "exit configuration-mode", Mode: terminal.ModeConfig}},
		Success: []terminal.Signature{terminal.Sig("candidate_discarded", `(?im)^\s*Exiting configuration mode\s*$`)},
	}
}
