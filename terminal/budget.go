package terminal

import (
	"context"
	"net/netip"

	"github.com/gatework/expect"
	"github.com/gatework/netops/v2/budget"
	"github.com/gatework/netops/v2/failure"
)

// outputBound is scoped to exactly one dialogue. Login, navigation,
// preparation and probes all go through the same admission boundary.
type outputBound struct {
	budget  *budget.Budget
	host    netip.Addr
	limit   int
	pending int
	release func()
}

func (s *Session) reserveOutput(ctx context.Context, command int64) (outputBound, error) {
	b := outputBound{budget: budget.FromContext(ctx), host: s.o.BudgetHost, limit: s.o.MaxOutput, release: func() {}}
	if command > 0 {
		b.limit = int(min(int64(b.limit), command))
		b.pending = b.limit
	}
	if b.budget != nil {
		n, release, err := b.budget.Acquire(ctx, b.host, int64(b.limit))
		if err != nil {
			return outputBound{}, err
		}
		b.limit, b.pending, b.release = int(n), int(n), release
	}
	return b, nil
}

func (b outputBound) options() []expect.MatchOption {
	return []expect.MatchOption{expect.WithTimeout(expect.NoTimeout), expect.WithOutputLimit(b.limit), expect.WithPendingLimit(b.pending)}
}

func outputLimit() error {
	return failure.Wrap(failure.CodeLimit, "terminal: response", expect.ErrOutputLimit)
}

func (b outputBound) charge(ctx context.Context, n int) error {
	if n > b.limit {
		return outputLimit()
	}
	if b.budget == nil {
		return nil
	}
	return b.budget.Charge(ctx, b.host, int64(n))
}

// A stale-input check or abort may run inside an active exchange. Never
// recursively acquire its reservation and block recovery on ourselves.
func (s *Session) pendingLimit(ctx context.Context) int {
	if b := budget.FromContext(ctx); b != nil {
		return int(max(1, min(int64(s.o.MaxOutput), b.Remaining(s.o.BudgetHost))))
	}
	return 0
}
