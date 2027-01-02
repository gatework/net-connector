package tftp

import (
	"container/list"
	"context"
	"errors"
	"net/netip"
	"os"
	"sync"
	"time"

	"github.com/gatework/net-connector/transfer"
	"github.com/gatework/netops/v2/failure"
)

// ticket is one reservation.
type ticket struct {
	s          *Server
	name       string
	spool      string
	peer       netip.Addr
	expires    time.Time
	waiting    *list.Element // guarded by s.mu, nil once claimed or removed
	committing bool          // guarded by s.mu

	once sync.Once
	done chan struct{}
	rec  transfer.Receipt
	err  error

	// File handoff is independent of server admission. Removing a file must
	// not block reservations or unrelated uploads under the server mutex.
	fileMu    sync.Mutex
	delivered bool
	released  bool
}

var _ transfer.RecoverableReservation = (*ticket)(nil)

func (t *ticket) File() string { return t.name }

// Wait blocks until the upload completes, ctx ends or the reservation
// expires. A commit in progress can publish a receipt after a timeout.
// A later Wait returns that receipt once published.
func (t *ticket) Wait(ctx context.Context) (transfer.Receipt, error) {
	// Once published, a receipt belongs to the caller even if its wait
	// context has since expired.
	select {
	case <-t.done:
		return t.result()
	default:
	}
	timer := time.NewTimer(t.expires.Sub(t.s.o.Now()))
	defer timer.Stop()
	var waitErr error
	select {
	case <-t.done:
		return t.result()
	case <-ctx.Done():
		code := failure.CodeCancelled
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			code = failure.CodeTimeout
		}
		waitErr = failure.Wrap(code, "tftp: wait", ctx.Err())
	case <-timer.C:
		t.abort(failure.New(failure.CodeTimeout, "tftp: reservation expired"))
		waitErr = failure.New(failure.CodeTimeout, "tftp: wait")
	}
	// Prefer a result published concurrently with expiry or cancellation.
	// Once commit starts, abort cannot finish the ticket for us.
	select {
	case <-t.done:
		return t.result()
	default:
		return transfer.Receipt{}, waitErr
	}
}

// Cancel stops an upload until it starts committing the verified file.
func (t *ticket) Cancel() {
	t.abort(failure.New(failure.CodeCancelled, "tftp: reservation cancelled"))
}

// Release prevents a future handoff. If a commit is still running, receive
// performs the removal after publishing the result. No waiter is started.
func (t *ticket) Release() error {
	t.Cancel()
	t.fileMu.Lock()
	if !t.delivered {
		t.released = true
	}
	t.fileMu.Unlock()
	select {
	case <-t.done:
		return t.discardReleased()
	default:
		return nil
	}
}

// result is called only after done closes. Ownership is decided exactly
// once, even when Wait and Release race after an atomic rename.
func (t *ticket) result() (transfer.Receipt, error) {
	t.fileMu.Lock()
	defer t.fileMu.Unlock()
	if t.err != nil {
		return transfer.Receipt{}, t.err
	}
	if t.released {
		return transfer.Receipt{}, failure.New(failure.CodeCancelled, "tftp: receipt released")
	}
	t.delivered = true
	return t.rec, nil
}

func (t *ticket) discardReleased() error {
	t.fileMu.Lock()
	defer t.fileMu.Unlock()
	if !t.released || t.rec.Path == "" {
		return nil
	}
	if err := os.Remove(t.rec.Path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return failure.Wrap(failure.CodeStorage, "tftp: release", err)
	}
	t.rec.Path = ""
	return nil
}

func (t *ticket) abort(err error) {
	t.s.mu.Lock()
	defer t.s.mu.Unlock()
	if t.committing {
		return
	}
	// An in-flight upload has its own private spool and cannot publish
	// after cancellation. Its eventual cleanup checks the ticket identity.
	t.s.remove(t)
	t.finish(transfer.Receipt{}, err)
}

// beginCommit orders cancellation and publication under the same lock.
// The filesystem sync and rename then run without blocking other tickets.
func (t *ticket) beginCommit() error {
	t.s.mu.Lock()
	defer t.s.mu.Unlock()
	select {
	case <-t.done:
		return t.err
	default:
	}
	if t.s.closed {
		return failure.New(failure.CodeClosed, "tftp: server closed")
	}
	if !t.s.o.Now().Before(t.expires) {
		return failure.New(failure.CodeTimeout, "tftp: reservation expired")
	}
	t.committing = true
	return nil
}

func (t *ticket) finish(rec transfer.Receipt, err error) {
	t.once.Do(func() {
		t.rec, t.err = rec, err
		close(t.done)
	})
}
