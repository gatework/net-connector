package transport_test

import (
	"context"
	"errors"
	"fmt"
	"net"
	"slices"
	"testing"
	"time"

	"github.com/gatework/net-connector/transport"
	"github.com/gatework/netops/v2/failure"
)

func ExampleWithTrace() {
	ctx := transport.WithTrace(context.Background(), func(_ context.Context, ev transport.Event) {
		fmt.Println(ev.Attempt, ev.Kind, ev.Protocol)
	})
	attempt := transport.StartAttempt(ctx, transport.ProtocolSSH)
	attempt.Authentication(ctx, transport.PeerTarget, transport.AuthPublicKey)
	attempt.End(ctx, nil)
	// Output:
	// 1 attempt ssh
	// 1 authentication ssh
	// 1 connected ssh
}

func TestWithTrace_Routing(t *testing.T) {
	t.Parallel()
	type requestKey struct{}
	var events []transport.Event
	ctx := transport.WithTrace(context.WithValue(t.Context(), requestKey{}, 123), func(ctx context.Context, ev transport.Event) {
		if ctx.Value(requestKey{}) != 123 {
			t.Error("lost request context")
		}
		events = append(events, ev)
	})
	var calls int
	primary := dialFunc(func(ctx context.Context, _ transport.Target, _ transport.Auth, _ transport.Window) (transport.Connection, error) {
		attempt := transport.StartAttempt(ctx, transport.ProtocolSSH)
		calls++
		if calls%2 != 0 {
			err := failure.New(failure.CodeTimeout, "first route")
			attempt.End(ctx, err)
			return transport.Connection{}, err
		}
		client, peer := net.Pipe()
		t.Cleanup(func() { _ = peer.Close() })
		attempt.Authentication(ctx, transport.PeerTarget, transport.AuthPassword)
		attempt.End(ctx, nil)
		return transport.Connection{Stream: client, PasswordUsed: true}, nil
	})
	secondary := dialFunc(func(ctx context.Context, _ transport.Target, _ transport.Auth, _ transport.Window) (transport.Connection, error) {
		attempt := transport.StartAttempt(ctx, transport.ProtocolTelnet)
		err := failure.New(failure.CodeUnreachable, "second route")
		attempt.End(ctx, err)
		return transport.Connection{}, err
	})
	d := transport.Retrying{Dialer: transport.Fallback{Primary: primary, Secondary: secondary}, Retries: 1, Backoff: time.Nanosecond}
	want := []transport.Event{
		{Kind: transport.EventAttempt, Protocol: transport.ProtocolSSH, Attempt: 1},
		{Kind: transport.EventFailed, Protocol: transport.ProtocolSSH, Attempt: 1, Code: failure.CodeTimeout},
		{Kind: transport.EventFallback, Attempt: 1, Code: failure.CodeTimeout},
		{Kind: transport.EventAttempt, Protocol: transport.ProtocolTelnet, Attempt: 1},
		{Kind: transport.EventFailed, Protocol: transport.ProtocolTelnet, Attempt: 1, Code: failure.CodeUnreachable},
		{Kind: transport.EventRetry, Attempt: 2, Code: failure.CodeUnreachable},
		{Kind: transport.EventAttempt, Protocol: transport.ProtocolSSH, Attempt: 2},
		{Kind: transport.EventAuthentication, Protocol: transport.ProtocolSSH, Attempt: 2, Peer: transport.PeerTarget, Method: transport.AuthPassword},
		{Kind: transport.EventConnected, Protocol: transport.ProtocolSSH, Attempt: 2},
	}
	for range 2 {
		events = nil
		conn, err := d.Dial(ctx, transport.Target{}, transport.Auth{}, transport.Window{})
		if err != nil || conn.Stream == nil || !conn.PasswordUsed {
			t.Fatalf("dial password used=%t, err=%v", conn.PasswordUsed, err)
		}
		if err := conn.Stream.Close(); err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(events, want) {
			t.Fatalf("trace %+v, want %+v", events, want)
		}
	}
}

func TestWithTrace_OnlyKnownMetadata(t *testing.T) {
	t.Parallel()
	var events []transport.Event
	ctx := transport.WithTrace(t.Context(), func(_ context.Context, ev transport.Event) { events = append(events, ev) })
	const private = "private-input"
	attempt := transport.StartAttempt(ctx, private)
	attempt.Authentication(ctx, private, transport.AuthPassword)
	attempt.Authentication(ctx, transport.PeerTarget, private)
	attempt.End(ctx, failure.Wrap(private, private, errors.New(private)).Because(private))
	want := []transport.Event{
		{Kind: transport.EventAttempt, Attempt: 1},
		{Kind: transport.EventFailed, Attempt: 1, Code: failure.CodeInternal},
	}
	if !slices.Equal(events, want) {
		t.Fatal("trace contained untrusted metadata")
	}
}

func TestWithTrace_CancellationStopsRouting(t *testing.T) {
	t.Parallel()
	for _, kind := range []transport.EventKind{transport.EventFallback, transport.EventRetry} {
		t.Run(kind.String(), func(t *testing.T) {
			t.Parallel()
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			ctx = transport.WithTrace(ctx, func(_ context.Context, event transport.Event) {
				if event.Kind == kind {
					cancel()
				}
			})
			calls := 0
			refuse := dialFunc(func(context.Context, transport.Target, transport.Auth, transport.Window) (transport.Connection, error) {
				calls++
				return transport.Connection{}, failure.New(failure.CodeUnreachable, "test")
			})
			var d transport.Dialer = transport.Fallback{Primary: refuse, Secondary: refuse}
			if kind == transport.EventRetry {
				d = transport.Retrying{Dialer: refuse, Retries: 2, Backoff: time.Nanosecond}
			}
			if _, err := d.Dial(ctx, transport.Target{}, transport.Auth{}, transport.Window{}); calls != 1 ||
				failure.Primary(err) != failure.CodeCancelled || !errors.Is(err, context.Canceled) {
				t.Fatalf("dialed %d times, got %v", calls, err)
			}
		})
	}
}
