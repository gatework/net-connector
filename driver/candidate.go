package driver

import (
	"fmt"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/gatework/net-connector/terminal"
)

// CandidatePolicy declares which commands are edits, independently of the
// procedure that enters, checks, commits or exits the candidate.
type CandidatePolicy interface {
	CandidateRules() CandidateRules
}

// CandidateRules uses exact, full verbs. Shared candidates can survive a
// disconnect and require lock ownership and drift checks by the application.
type CandidateRules struct {
	EditVerbs []string
	Shared    bool
}

// Validate rejects the entire body before entering configuration mode. The
// editor accepts a single command, not a CLI program or a continued line.
func (rules CandidateRules) Validate(lines []string) error {
	if len(lines) == 0 {
		return fmt.Errorf("%w: empty candidate body", ErrUnsupported)
	}
	for _, line := range lines {
		verb, args, ok := strings.Cut(strings.TrimSpace(line), " ")
		if !ok || strings.TrimSpace(args) == "" || !slices.Contains(rules.EditVerbs, verb) ||
			!utf8.ValidString(line) || strings.ContainsFunc(line, unicode.IsControl) ||
			strings.ContainsAny(line, ";|&<>\\`{}") || !closedQuotes(line) {
			return fmt.Errorf("%w: invalid candidate edit", ErrUnsupported)
		}
	}
	return nil
}

// A quote of the other kind inside a description is literal. Escapes
// are rejected by Validate before scanning for unfinished quotations.
func closedQuotes(line string) bool {
	var quoted rune
	for _, r := range line {
		switch {
		case quoted != 0 && r == quoted:
			quoted = 0
		case quoted == 0 && (r == '\'' || r == '"'):
			quoted = r
		}
	}
	return quoted == 0
}

// LockAction identifies a shared candidate lock transition.
type LockAction uint8

// Lock transitions in acquisition and reverse release order.
const (
	AcquireConfigLock LockAction = iota + 1
	AcquireCommitLock
	ReleaseCommitLock
	ReleaseConfigLock
)

// SharedLock is a device lock request. The application owns the nonce and
// is responsible for checking the device listing before use and release.
type SharedLock struct {
	Action LockAction
	Token  string
	Admin  string
}

// SharedLocker declares the CLI syntax for a lock transition. An accepted
// reply does not establish ownership.
type SharedLocker interface {
	SharedLockCommand(lock SharedLock) (terminal.Command, error)
}
