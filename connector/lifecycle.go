package connector

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gatework/netops/v2/failure"
)

// The state lock protects admission only. No callback or blocking I/O runs
// under it. Only the admitted owner may touch the candidate handle.
type admission struct {
	mu                sync.Mutex
	active            *flight
	closing, cleaning atomic.Bool
}

type flight struct {
	cancel   context.CancelFunc
	done     chan struct{}
	transfer bool // Independent I/O after the last CLI operation, guarded by gate.mu.
}

func (s *Session) acquire(ctx context.Context, kind OpKind, candidate bool) (context.Context, func(error), error) {
	return s.acquireOp(ctx, &operation{kind: kind}, candidate)
}

func (s *Session) acquireOp(ctx context.Context, op *operation, candidate bool) (context.Context, func(error), error) {
	active, ctx, err := s.admit(ctx)
	// The caller owns the flight only after begin returns. An observer
	// can unwind this goroutine with Goexit, even through a recover.
	handedOff := false
	defer func() {
		if active != nil && !handedOff {
			s.endFlight(active)
		}
	}()
	ctx = s.begin(ctx, op)
	if err == nil && !candidate && s.candidate != nil {
		err = failure.New(failure.CodeBusy, "connector: session").Because("candidate_open")
	}
	if err != nil {
		s.finish(ctx, err)
		return ctx, nil, err
	}
	done := func(err error) {
		defer s.endFlight(active)
		s.finish(ctx, err)
	}
	handedOff = true
	return ctx, done, nil
}

func (s *Session) endFlight(active *flight) {
	active.cancel()
	s.gate.mu.Lock()
	s.gate.active = nil
	close(active.done)
	s.gate.mu.Unlock()
}

func (s *Session) admit(ctx context.Context) (*flight, context.Context, error) {
	s.gate.mu.Lock()
	defer s.gate.mu.Unlock()
	if s.gate.closing.Load() {
		return nil, ctx, failure.New(failure.CodeClosed, "connector: session").Because("desynced")
	}
	if s.gate.active != nil {
		return nil, ctx, failure.New(failure.CodeBusy, "connector: session")
	}
	if !s.t.Healthy() {
		s.candidate = nil
		return nil, ctx, failure.New(failure.CodeClosed, "connector: session").Because("desynced")
	}
	var cancel context.CancelFunc
	if s.deviceDeadline.IsZero() {
		ctx, cancel = context.WithCancel(ctx)
	} else {
		ctx, cancel = context.WithDeadline(ctx, s.deviceDeadline)
	}
	s.gate.active = &flight{cancel: cancel, done: make(chan struct{})}
	return s.gate.active, ctx, nil
}

func closed() error { return failure.New(failure.CodeClosed, "connector: session").Because("closing") }

func (s *Session) allowed(ctx context.Context, write bool) error {
	if s.gate.closing.Load() {
		return closed()
	}
	if err := ctx.Err(); err != nil {
		return failure.Wrap(failure.Primary(err), "connector: cancelled", err)
	}
	if write {
		if err := s.guardWrite("connector: change"); err != nil {
			return err
		}
		if op := current(ctx); op != nil && op.proof != nil {
			return s.checkProof(*op.proof)
		}
	}
	return nil
}

func (s *Session) allowWrite() bool {
	return !s.gate.closing.Load() || s.gate.cleaning.Load()
}

// A pooled session may outlive its dial request. Keep only the public
// correlation ID, never request values or the login operation.
func cleanupContext(ctx context.Context) context.Context {
	return WithCorrelationID(context.Background(), correlationID(ctx))
}

// Done can precede consumption of the final prompt or publication of a
// partial write receipt. Let its owner finish before starting cleanup.
func (s *Session) retireOnDisconnect(ctx context.Context) {
	<-s.t.Done()
	s.gate.mu.Lock()
	active := s.gate.active
	s.gate.mu.Unlock()
	if active != nil && !s.gate.closing.Load() {
		<-active.done
	}
	if !s.gate.closing.Load() {
		_ = s.CloseContext(ctx)
	}
}

func (s *Session) close(ctx context.Context) {
	s.gate.mu.Lock()
	s.gate.closing.Store(true)
	active := s.gate.active
	transfer := active != nil && active.transfer
	s.gate.mu.Unlock()
	if active != nil {
		select {
		case <-s.t.Done():
			// An explicit closer can race the same buffered final response.
			if transfer {
				active.cancel()
			}
		default:
			active.cancel()
		}
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), logoutTimeout)
	defer cancel()
	var drain error
	// Arm cleanup before the first logout observer. Close is guarded by
	// sync.Once, so a later caller cannot recover a stranded stream or slot.
	started := false
	defer func() {
		s.disconnect(ctx, drain)
		if started {
			s.finish(ctx, s.closeErr)
			s.emit(ctx, outcome(SessionClosed, s.closeErr))
		}
	}()
	ctx = s.start(ctx, OpLogout)
	started = true
	s.emit(ctx, Event{Kind: SessionClosing})
	if active != nil {
		select {
		case <-active.done:
		case <-ctx.Done():
			active.cancel()
			drain = failure.Wrap(failure.CodeTimeout, "connector: drain", ctx.Err())
		}
	}
	if drain == nil {
		s.candidate = nil
		if s.t.Healthy() {
			s.gate.cleaning.Store(true)
			err := s.t.Logout(ctx)
			s.gate.cleaning.Store(false)
			s.emit(ctx, outcome(LogoutFinished, err))
		}
	}
}

// disconnect closes the terminal and returns the device slot. Store the
// result before SlotReleased, whose observer can exit the closing goroutine.
func (s *Session) disconnect(ctx context.Context, drain error) {
	if s.release != nil {
		defer func() {
			s.release()
			s.emit(ctx, Event{Kind: SlotReleased})
		}()
	}
	if s.t != nil {
		s.closeErr = closeError(s.t.Close())
	}
	if drain != nil {
		s.closeErr = errors.Join(drain, s.closeErr)
	}
}

// restore is bounded even if the caller has gone away. A synchronized
// configuration prompt must never be lent to the next ordinary operation.
func (s *Session) restore(ctx context.Context) error {
	if !s.t.Configuring() || !s.t.Healthy() || s.gate.closing.Load() {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if err := s.t.Leave(ctx); err != nil {
		return errors.Join(err, closeError(s.t.Close()))
	}
	return nil
}
