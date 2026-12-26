package paloalto

import (
	"fmt"
	"regexp"

	"github.com/gatework/net-connector/driver"
	"github.com/gatework/net-connector/terminal"
)

// CandidateRules declares PAN-OS's persistent shared candidate.
func (PANOS) CandidateRules() driver.CandidateRules {
	return driver.CandidateRules{Shared: true, EditVerbs: []string{"set", "delete"}}
}

var lockWord = regexp.MustCompile(`^[a-zA-Z0-9_.-]{1,63}$`)

// SharedLockCommand renders a single device-side transition. The caller
// verifies lock ownership by reading the corresponding listing afterwards.
func (PANOS) SharedLockCommand(lock driver.SharedLock) (terminal.Command, error) {
	var text string
	switch lock.Action {
	case driver.AcquireConfigLock, driver.AcquireCommitLock:
		if lockWord.MatchString(lock.Token) && lock.Admin == "" {
			kind := "config-lock"
			if lock.Action == driver.AcquireCommitLock {
				kind = "commit-lock"
			}
			text = "request " + kind + " add comment " + lock.Token
		}
	case driver.ReleaseConfigLock:
		if lock.Admin == "" && lock.Token == "" {
			text = "request config-lock remove"
		}
	case driver.ReleaseCommitLock:
		if lockWord.MatchString(lock.Admin) && lock.Token == "" {
			text = "request commit-lock remove admin " + lock.Admin
		}
	}
	if text == "" {
		return terminal.Command{}, fmt.Errorf("%w: invalid lock request", driver.ErrUnsupported)
	}
	return terminal.Command{Text: text, Sensitive: true, RequireMode: terminal.ModePrivileged, ExpectMode: terminal.ModePrivileged}, nil
}
