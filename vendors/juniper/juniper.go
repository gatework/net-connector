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
	driver.Fingerprint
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

// New returns the Junos platform.
func New() Junos {
	return Junos{
		Base:        driver.NewBase("juniper", Grammar()),
		ConfigRead:  family.Read("show configuration | display set | no-more"),
		Verbs:       driver.Verbs{"show", "ping", "traceroute"},
		Matcher:     driver.Matcher{Vendor: regexp.MustCompile(`\bjuniper\b`), OS: regexp.MustCompile(`^junos$`)},
		Fingerprint: driver.Fingerprint{Probe: "show version", Output: regexp.MustCompile(`(?m)^Junos:\s|\bJUNOS .*(?:Software|Kernel)`)},
	}
}

// Junos commit evidence.
var (
	commitOK        = terminal.Sig("commit_ok", `(?im)^\s*commit complete\s*$`)
	commitConfirmed = terminal.Sig("commit_confirmed", `(?im)^\s*commit confirmed will be automatically rolled back in (?P<confirm_minutes>\d+) minutes? unless confirmed`)
	commitFailed    = []terminal.Signature{
		terminal.Sig("commit_check_failed", `(?i)configuration check-out failed|commit failed`),
		terminal.Sig("candidate_locked", `(?i)configuration database (?:locked|modified)`),
	}
)

func enterCandidate() terminal.Command {
	return terminal.Command{Text: "configure exclusive", Mode: terminal.ModePrivileged}
}

func leave() terminal.Command { return terminal.Command{Text: "exit configuration-mode"} }

// commitSteps check and commit the candidate, then leave it. With Confirm
// the commit rolls back unless confirmed: the steps do not confirm it.
func commitSteps(o driver.CommitOptions) ([]terminal.Command, []terminal.Signature, error) {
	if o.Confirm < 0 || o.Confirm > 60 {
		return nil, nil, fmt.Errorf("%w: confirm minutes", driver.ErrUnsupported)
	}
	commit := "commit"
	success := []terminal.Signature{commitOK}
	if o.Confirm > 0 {
		commit = "commit confirmed " + strconv.Itoa(o.Confirm)
		success = []terminal.Signature{commitConfirmed}
	}
	if o.Comment != "" {
		if strings.ContainsAny(o.Comment, "\"\\") {
			return nil, nil, fmt.Errorf("%w: commit comment", driver.ErrUnsupported)
		}
		commit += " comment " + strconv.Quote(o.Comment)
	}
	return []terminal.Command{
		{Text: "commit check", Timeout: 5 * time.Minute},
		{Text: commit, Timeout: 5 * time.Minute},
		leave(),
	}, success, nil
}

// CommitProcedure loads body into an exclusive candidate, checks it and
// commits. With Confirm it commits with automatic rollback and leaves the
// commit pending (Receipt.Values["confirm_minutes"]); ConfirmProcedure
// confirms it.
func (Junos) CommitProcedure(body []string, o driver.CommitOptions) (terminal.Procedure, error) {
	if len(body) == 0 {
		return terminal.Procedure{}, fmt.Errorf("%w: empty commit body", driver.ErrUnsupported)
	}
	commit, success, err := commitSteps(o)
	if err != nil {
		return terminal.Procedure{}, err
	}
	steps := []terminal.Command{enterCandidate()}
	for _, l := range body {
		steps = append(steps, terminal.Command{Text: l, Mode: terminal.ModeConfig})
	}
	return terminal.Procedure{Name: "commit", Steps: append(steps, commit...), Success: success, Failure: commitFailed}, nil
}

// ConfirmProcedure confirms a pending "commit confirmed": a plain commit
// in a fresh exclusive candidate.
func (Junos) ConfirmProcedure() terminal.Procedure {
	return terminal.Procedure{
		Name:    "confirm",
		Steps:   []terminal.Command{enterCandidate(), {Text: "commit", Mode: terminal.ModeConfig, Timeout: 5 * time.Minute}, leave()},
		Success: []terminal.Signature{commitOK},
		Failure: commitFailed,
	}
}

// OpenCandidate enters an exclusive candidate; Junos discards it when the
// session leaves configuration mode.
func (Junos) OpenCandidate() terminal.Procedure {
	return terminal.Procedure{
		Name:    "candidate_open",
		Steps:   []terminal.Command{enterCandidate()},
		Success: []terminal.Signature{terminal.Sig("candidate_open", `(?im)^\s*Entering configuration mode\s*$`)},
		Failure: []terminal.Signature{commitFailed[1]},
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
	steps, success, err := commitSteps(o)
	if err != nil {
		return terminal.Procedure{}, err
	}
	steps[0].Mode = terminal.ModeConfig
	return terminal.Procedure{Name: "candidate_commit", Steps: steps, Success: success, Failure: commitFailed}, nil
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
