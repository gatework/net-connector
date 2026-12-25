package transport_test

import (
	"context"
	"testing"
	"time"

	"github.com/gatework/net-connector/transport"
	"github.com/gatework/netops/failure"
)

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

func TestFetcherOf(t *testing.T) {
	t.Parallel()
	file := &struct {
		transport.Dialer
		transport.Fetcher
	}{}
	cycle := &transport.Retrying{}
	cycle.Dialer = &transport.Fallback{Primary: cycle}
	for _, tt := range []struct {
		name   string
		dialer transport.Dialer
		found  bool
	}{
		{name: "values", dialer: transport.Retrying{Dialer: transport.Fallback{Primary: file}}, found: true},
		{name: "pointers", dialer: &transport.Fallback{Primary: &transport.Retrying{Dialer: file}}, found: true},
		{name: "only secondary", dialer: &transport.Fallback{Primary: dialFunc(nil), Secondary: file}},
		{name: "nil wrapper", dialer: (*transport.Retrying)(nil)},
		{name: "cycle", dialer: cycle},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, ok := transport.FetcherOf(tt.dialer)
			if ok != tt.found || ok && got != file || !ok && got != nil {
				t.Fatalf("FetcherOf = %T, %v", got, ok)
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
