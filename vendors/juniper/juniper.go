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

// Junos is a Junos device.
type Junos struct {
	driver.Base
	family.ConfigRead
	driver.Verbs
	driver.Matcher
}

var (
	_ driver.Committer       = Junos{}
	_ driver.CommitConfirmer = Junos{}
	_ driver.ConfigReader    = Junos{}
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
	g.Preparation = []string{"set cli screen-length 0", "set cli screen-width 0"}
	g.Rules = []terminal.Rule{
		// Leaving an exclusive candidate discards it; that is the intended
		// cleanup after a failed commit.
		{Name: "discard_uncommitted", Pattern: `(?i)Exit with uncommitted changes\? \[yes,no\] \(yes\)`, Reply: terminal.Answer("yes")},
	}
	g.Questions = append(g.Questions, `(?i)\[yes,no\](?: \((?:yes|no)\))?\s*`)
	return g
}

// New returns the Junos platform.
func New() Junos {
	return Junos{
		Base:       driver.NewBase("juniper", Grammar()),
		ConfigRead: family.Read("show configuration | display set | no-more"),
		Verbs:      driver.Verbs{"show", "ping", "traceroute"},
		Matcher:    driver.Matcher{Vendor: regexp.MustCompile(`\bjuniper\b`), OS: regexp.MustCompile(`^junos$`)},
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
	if len(body) == 0 || o.Confirm < 0 || o.Confirm > 60 {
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
	steps := []terminal.Command{
		{Text: "configure exclusive", Mode: terminal.ModePrivileged},
		{Text: "run show system commit", Mode: terminal.ModeConfig},
	}
	for _, line := range body {
		steps = append(steps, terminal.Command{Text: line, Mode: terminal.ModeConfig})
	}
	check := len(steps)
	steps = append(steps, terminal.Command{Text: "commit check", Timeout: commitTimeout},
		terminal.Command{Text: command, Timeout: commitTimeout}, terminal.Command{Text: "exit configuration-mode"})
	return terminal.Procedure{Name: "commit", Steps: steps, Evidence: map[int]terminal.StepEvidence{
		0: {Failure: []terminal.Signature{locked}},
		1: {
			Success: []terminal.Signature{terminal.Sig("no_commit_pending", currentEntry+`[ \t]*$`)},
			Failure: []terminal.Signature{terminal.Sig("commit_already_pending", pendingEntry)},
		},
		check:     {Success: []terminal.Signature{checked}, Failure: []terminal.Signature{commitFailed}},
		check + 1: {Success: []terminal.Signature{success}, Failure: []terminal.Signature{commitFailed}},
	}}, nil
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
