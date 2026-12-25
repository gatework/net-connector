// Package transport opens interactive byte streams to devices. It knows
// nothing about prompts or vendors. A Connection carries the stream and
// the password-use fact needed for in-band login by package terminal.
//
// Errors carry netops failure codes: CodeUnreachable and CodeTimeout for
// connection failures (retryable), CodeHostKey for an untrusted host key
// and CodeAuth for refused credentials (never retried).
package transport

import (
	"context"
	"errors"
	"io"
	"math"
	"net"
	"strconv"
	"time"

	"github.com/gatework/netops/failure"
	"github.com/gatework/netops/secret"
)

// Target is the management address of a device.
type Target struct {
	Host string // address or name
	Port int    // zero uses the protocol default
}

// Address returns "host:port".
func (t Target) Address(defaultPort int) string {
	p := t.Port
	if p == 0 {
		p = defaultPort
	}
	return net.JoinHostPort(t.Host, strconv.Itoa(p))
}

// Auth is what the transport authenticates with.
type Auth struct {
	Username     string
	Password     secret.Secret
	IdentityFile string
	Passphrase   secret.Secret
}

// Window is the terminal size requested from the device.
type Window struct {
	Width, Height int
	Type          string // "vt100" when empty
}

// Connection transfers ownership of a successful dial's stream to the
// caller. PasswordUsed is true only when this target has already received
// its login password. Jump authentication and public keys do not consume it.
type Connection struct {
	Stream       io.ReadWriteCloser
	PasswordUsed bool
}

// Dialer opens interactive streams. On failure it cleans up its resources
// and marks any error after a credential offer with AfterAuthentication.
type Dialer interface {
	Dial(ctx context.Context, t Target, a Auth, w Window) (Connection, error)
}

// Retrying retries connection failures that happen before authentication:
// refused, unreachable or timed out. Authentication and host key failures
// are returned at once, so a wrong password is never repeated.
type Retrying struct {
	Dialer
	// Retries is the number of extra attempts; at most 5.
	Retries int
	// Backoff is the wait before the first retry, growing linearly; zero
	// means one second.
	Backoff time.Duration
}

// Dial dials with retries.
func (r Retrying) Dial(ctx context.Context, t Target, a Auth, w Window) (Connection, error) {
	wait := r.Backoff
	if wait <= 0 {
		wait = time.Second
	}
	conn, err := dial(ctx, r.Dialer, t, a, w)
	for i := 1; i <= min(r.Retries, 5) && Retryable(err); i++ {
		// Saturate rather than wrapping a long backoff into an instant retry.
		delay := min(wait, time.Duration(math.MaxInt64)/time.Duration(i)) * time.Duration(i)
		select {
		case <-ctx.Done():
			return Connection{}, Classify("transport: dial", ctx.Err())
		case <-time.After(delay):
		}
		conn, err = dial(nextRound(ctx, i, err), r.Dialer, t, a, w)
	}
	return conn, err
}

// dial rechecks cancellation after a routing callback. An explicit
// password-use fact also fences retries from a custom dialer that did
// not attach AfterAuthentication to its error.
func dial(ctx context.Context, d Dialer, t Target, a Auth, w Window) (Connection, error) {
	if err := ctx.Err(); err != nil {
		return Connection{}, Classify("transport: dial", err)
	}
	if d == nil {
		return Connection{}, failure.New(failure.CodeInvalid, "transport: missing dialer")
	}
	conn, err := d.Dial(ctx, t, a, w)
	if err != nil && conn.PasswordUsed {
		return Connection{}, AfterAuthentication(err)
	}
	return conn, err
}

type authenticatedDialError struct{ cause error }

func (e authenticatedDialError) Error() string { return e.cause.Error() }
func (e authenticatedDialError) Unwrap() error { return e.cause }

// AfterAuthentication marks a dial error as unsafe to retry once a
// credential has been offered on this connection or its jump host.
// The original failure code, reason and cause remain accessible.
func AfterAuthentication(err error) error {
	if err == nil {
		return nil
	}
	return authenticatedDialError{cause: err}
}

// Retryable reports whether err is a connection failure that happened
// before any credential was sent.
func Retryable(err error) bool {
	if _, used := errors.AsType[authenticatedDialError](err); used {
		return false
	}
	codes := failure.Classify(err)
	for _, code := range codes {
		if code != failure.CodeUnreachable && code != failure.CodeTimeout {
			return false
		}
	}
	return len(codes) > 0
}

// Classify maps a network error to a failure code.
func Classify(op string, err error) error {
	if err == nil {
		return nil
	}
	var coded failure.Coded
	if errors.As(err, &coded) {
		return err
	}
	code := failure.CodeUnreachable
	if ne, ok := errors.AsType[net.Error](err); ok && ne.Timeout() {
		code = failure.CodeTimeout
	}
	switch {
	case errors.Is(err, context.Canceled):
		code = failure.CodeCancelled
	case errors.Is(err, context.DeadlineExceeded):
		code = failure.CodeTimeout
	}
	return failure.Wrap(code, op, err)
}

// Fetcher copies a file from the device over the transport itself, such
// as SFTP over SSH: a pull that needs no server on the operator's side.
type Fetcher interface {
	// Fetch copies the device file path into w, failing with CodeLimit
	// beyond limit bytes, and returns the bytes copied.
	Fetch(ctx context.Context, t Target, a Auth, path string, w io.Writer, limit int64) (int64, error)
}

// FetcherOf finds a Fetcher in d or in the dialers it wraps: Retrying's
// dialer and Fallback's primary.
func FetcherOf(d Dialer) (Fetcher, bool) {
	// Only pointer wrappers can form cycles. Value dialers may contain
	// functions or slices, so never compare those as interface keys.
	seen := make(map[Dialer]bool)
	for d != nil {
		if f, ok := d.(Fetcher); ok {
			return f, true
		}
		switch w := d.(type) {
		case Retrying:
			d = w.Dialer
		case *Retrying:
			if w == nil || seen[w] {
				return nil, false
			}
			seen[w] = true
			d = w.Dialer
		case Fallback:
			d = w.Primary
		case *Fallback:
			if w == nil || seen[w] {
				return nil, false
			}
			seen[w] = true
			d = w.Primary
		default:
			return nil, false
		}
	}
	return nil, false
}

// Fallback dials Secondary when Primary fails before authentication, such
// as SSH refused on a device that only runs Telnet. Authentication and
// host key failures are returned at once: a credential is never offered
// twice.
type Fallback struct {
	Primary, Secondary Dialer
}

// Dial dials Primary, then Secondary.
func (f Fallback) Dial(ctx context.Context, t Target, a Auth, w Window) (Connection, error) {
	s, err := dial(ctx, f.Primary, t, a, w)
	if err == nil || !Retryable(err) || f.Secondary == nil || ctx.Err() != nil {
		return s, err
	}
	traceOf(ctx).emit(ctx, Event{Kind: EventFallback}, err)
	s, err2 := dial(ctx, f.Secondary, t, a, w)
	if err2 != nil {
		// Report the result of the route reached by fallback first. Keep
		// the initial connection failure available in the error chain.
		return Connection{}, errors.Join(err2, err)
	}
	return s, nil
}
