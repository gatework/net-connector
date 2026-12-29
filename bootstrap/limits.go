package bootstrap

import (
	"context"
	"sync"
	"time"

	"github.com/gatework/net-connector/connector"
	"github.com/gatework/net-connector/terminal"
	"github.com/gatework/netops/v2/batch"
	"github.com/gatework/netops/v2/budget"
	"github.com/gatework/netops/v2/failure"
)

const (
	serviceSessions   = 16
	perDeviceSessions = 2
)

// ServiceLimits applies the operator service defaults to a family of requests.
// Share one value across transports and dialers. The zero value is ready for use.
// Do not copy it after first use.
type ServiceLimits struct {
	once sync.Once
	pool *connector.Limiter
	err  error
}

// Request shares connection admission while accounting for each request's
// output separately. On success the caller must always call cancel.
func (s *ServiceLimits) Request(ctx context.Context) (context.Context, context.CancelFunc, error) {
	ctx, err := s.Local(ctx)
	if err != nil {
		return nil, nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	return ctx, cancel, nil
}

// Local accounts for the same resources as a service request while retaining
// the foreground CLI's deadline and signal handling.
func (s *ServiceLimits) Local(ctx context.Context) (context.Context, error) {
	s.once.Do(func() { s.pool, s.err = connector.NewLimiter(serviceSessions, perDeviceSessions) })
	if s.err != nil {
		return nil, s.err
	}
	return bindLimits(ctx, s.pool, budget.Limits{})
}

// LocalCollection admits a single foreground read-only collection after worker
// selection. Install it once for the whole command, never for individual groups.
// A service request, write, or scheduled job must use its own shared limits.
func LocalCollection(ctx context.Context, workers int) (context.Context, error) {
	if workers < 0 || workers > batch.MaxWorkers {
		return nil, failure.New(failure.CodeInvalid, "collection workers")
	}
	if workers == 0 {
		workers = batch.DefaultWorkers
	}
	// Keep room for independent file connections in small collections.
	pool, err := connector.NewLimiter(max(serviceSessions, workers), perDeviceSessions)
	if err != nil {
		return nil, err
	}
	// Each active dialogue reserves its maximum, even for a short reply. These
	// are admission tokens, not allocated buffers. Charge retained bytes against
	// a separate finite fleet budget, retaining the device and result defaults.
	inFlight := max(256<<20, int64(workers)*terminal.DefaultMaxOutput)
	return bindLimits(ctx, pool, budget.Limits{
		InFlight: inFlight,
		Request:  min(inFlight, 1<<30),
	})
}

func bindLimits(ctx context.Context, pool *connector.Limiter, limits budget.Limits) (context.Context, error) {
	ctx = connector.WithLimiter(ctx, pool)
	if budget.FromContext(ctx) != nil {
		return ctx, nil
	}
	b, err := budget.New(limits)
	if err != nil {
		return nil, err
	}
	return budget.WithContext(ctx, b), nil
}
