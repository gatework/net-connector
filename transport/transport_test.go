package transport_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/gatework/net-connector/transport"
	"github.com/gatework/netops/v2/failure"
)

func TestDialBoundaryPreservesCodesWithoutAdapterText(t *testing.T) {
	t.Parallel()
	const private = "private-marker"
	auth := failure.New(failure.CodeAuth, private).Because(private)
	timeout := failure.New(failure.CodeTimeout, private)
	raw := fmt.Errorf("%s: %w", private, errors.Join(timeout, auth))
	d := dialFunc(func(context.Context, transport.Target, transport.Auth, transport.Window) (transport.Connection, error) {
		return transport.Connection{}, raw
	})
	_, dialErr := transport.Dial(t.Context(), d, transport.Target{}, transport.Auth{}, transport.Window{})
	for _, err := range []error{dialErr, transport.Classify("test", raw), transport.AfterAuthentication(raw)} {
		if !errors.Is(err, raw) || !errors.Is(err, auth) || !errors.Is(err, timeout) || transport.Retryable(err) ||
			!slices.Equal(failure.Classify(err), []failure.Code{failure.CodeTimeout, failure.CodeAuth}) {
			t.Fatal("lost failure codes, cause or retry fence")
		}
		var log bytes.Buffer
		slog.New(slog.NewJSONHandler(&log, nil)).ErrorContext(t.Context(), "test", "err", err)
		if strings.Contains(fmt.Sprintf("%v %+v %#v %s", err, err, err, log.String()), private) || failure.Reason(err) != "" {
			t.Fatal("adapter text visible outside transport")
		}
	}
	marked := transport.AfterAuthentication(fmt.Errorf("%s: %w", private, timeout))
	if transport.Retryable(transport.Classify("test", marked)) || !errors.Is(marked, timeout) {
		t.Fatal("post-authentication timeout is unsafe to retry")
	}
}

func TestDialRejectsTypedNil(t *testing.T) {
	t.Parallel()
	var d dialFunc
	_, err := transport.Dial(t.Context(), d, transport.Target{}, transport.Auth{}, transport.Window{})
	if failure.Primary(err) != failure.CodeInvalid {
		t.Fatalf("missing transport: %v", err)
	}
}

type dialFunc func(context.Context, transport.Target, transport.Auth, transport.Window) (transport.Connection, error)

func (f dialFunc) Dial(ctx context.Context, t transport.Target, a transport.Auth, w transport.Window) (transport.Connection, error) {
	return f(ctx, t, a, w)
}

func TestRetryingFallbackStopsOnAuthenticationFailure(t *testing.T) {
	t.Parallel()
	for _, code := range []failure.Code{failure.CodeAuth, failure.CodeLocked, failure.CodeHostKey} {
		t.Run(string(code), func(t *testing.T) {
			t.Parallel()
			var primary, secondary int
			f := transport.Fallback{
				Primary: dialFunc(func(context.Context, transport.Target, transport.Auth, transport.Window) (transport.Connection, error) {
					primary++
					return transport.Connection{}, failure.New(failure.CodeUnreachable, "primary")
				}),
				Secondary: dialFunc(func(context.Context, transport.Target, transport.Auth, transport.Window) (transport.Connection, error) {
					secondary++
					return transport.Connection{}, failure.New(code, "secondary")
				}),
			}
			d := transport.Retrying{Dialer: f, Retries: 1, Backoff: time.Nanosecond}
			_, err := d.Dial(t.Context(), transport.Target{}, transport.Auth{}, transport.Window{})
			if primary != 1 || secondary != 1 || failure.Primary(err) != code {
				t.Fatalf("primary=%d secondary=%d error=%v", primary, secondary, err)
			}
		})
	}
}

func TestDialPreservesSelectedFetcher(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name      string
		published transport.Fetcher
	}{
		{"dialer default", nil},
		{"connection override", &struct{ transport.Fetcher }{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			leaf := &struct {
				transport.Dialer
				transport.Fetcher
			}{}
			leaf.Dialer = dialFunc(func(context.Context, transport.Target, transport.Auth, transport.Window) (transport.Connection, error) {
				stream, peer := net.Pipe()
				t.Cleanup(func() { _ = stream.Close(); _ = peer.Close() })
				return transport.Connection{Stream: stream, Fetcher: tc.published}, nil
			})
			route := transport.Fallback{Primary: transport.Retrying{Dialer: leaf}}
			conn, err := transport.Dial(t.Context(), route, transport.Target{}, transport.Auth{}, transport.Window{})
			want := tc.published
			if want == nil {
				want = leaf
			}
			if err != nil || conn.Fetcher != want {
				t.Fatalf("route fetcher %T: %v", conn.Fetcher, err)
			}
		})
	}
}

func TestRetrying_PostAuthenticationStopsAllRoutes(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name string
		used bool
	}{
		{name: "explicit error marker"},
		{name: "explicit password use", used: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			calls := 0
			failed := dialFunc(func(context.Context, transport.Target, transport.Auth, transport.Window) (transport.Connection, error) {
				calls++
				var err error = failure.New(failure.CodeTimeout, "test")
				if !tt.used {
					err = transport.AfterAuthentication(err)
				}
				return transport.Connection{PasswordUsed: tt.used}, err
			})
			d := transport.Retrying{Dialer: transport.Fallback{Primary: failed, Secondary: failed}, Retries: 2, Backoff: time.Nanosecond}
			_, err := d.Dial(t.Context(), transport.Target{}, transport.Auth{}, transport.Window{})
			if calls != 1 || failure.Primary(err) != failure.CodeTimeout || transport.Retryable(err) {
				t.Fatalf("dialed %d times, got %v", calls, err)
			}
		})
	}
}
