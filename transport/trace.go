package transport

import (
	"context"
	"io"

	"github.com/gatework/net-connector/internal/extension"
	"github.com/gatework/netops/v2/failure"
)

// EventKind identifies a transport lifecycle boundary.
type EventKind string

// Events describe actual attempts and the decisions between them.
const (
	EventUnset          EventKind = ""
	EventAttempt        EventKind = "attempt"
	EventRetry          EventKind = "retry"
	EventFallback       EventKind = "fallback"
	EventAuthentication EventKind = "authentication"
	EventConnected      EventKind = "connected"
	EventFailed         EventKind = "failed"
)

// String returns the event name.
func (k EventKind) String() string { return string(k) }

// Valid reports whether k names a supported event.
func (k EventKind) Valid() bool {
	return k == EventAttempt || k == EventRetry || k == EventFallback ||
		k == EventAuthentication || k == EventConnected || k == EventFailed
}

// Protocol describes the transport without disclosing its endpoint.
type Protocol string

// ProtocolUnset also represents custom dialers and routing decisions.
const (
	ProtocolUnset  Protocol = ""
	ProtocolSSH    Protocol = "ssh"
	ProtocolTelnet Protocol = "telnet"
)

// String returns the protocol name.
func (p Protocol) String() string { return string(p) }

// Valid reports whether p names a built-in protocol.
func (p Protocol) Valid() bool { return p == ProtocolSSH || p == ProtocolTelnet }

// Peer identifies the party receiving a credential.
type Peer string

// A jump host and its destination authenticate separately.
const (
	PeerUnset  Peer = ""
	PeerTarget Peer = "target"
	PeerJump   Peer = "jump"
)

// String returns the peer's role.
func (p Peer) String() string { return string(p) }

// Valid reports whether p identifies an authentication peer.
func (p Peer) Valid() bool { return p == PeerTarget || p == PeerJump }

// AuthMethod is the mechanism used to offer a credential.
type AuthMethod string

// Authentication mechanisms reported by the SSH transport.
const (
	AuthUnset               AuthMethod = ""
	AuthPassword            AuthMethod = "password"
	AuthPublicKey           AuthMethod = "public_key"
	AuthKeyboardInteractive AuthMethod = "keyboard_interactive"
)

// String returns the authentication method name.
func (m AuthMethod) String() string { return string(m) }

// Valid reports whether m is a known authentication method.
func (m AuthMethod) Valid() bool {
	return m == AuthPassword || m == AuthPublicKey || m == AuthKeyboardInteractive
}

// Event is a metadata-only snapshot. Attempt is the one-based retry round.
// Fallback stays in the current round. Retry announces the next round.
// Only authentication events have a Peer and Method.
type Event struct {
	Kind     EventKind
	Protocol Protocol
	Peer     Peer
	Method   AuthMethod
	Attempt  int
	Code     failure.Code
	Reason   string
}

type traceKey struct{}

type trace struct {
	observe func(context.Context, Event)
	round   int
}

// WithTrace installs a synchronous observer for this call. Observers must
// return promptly and be safe for concurrent calls. A nil observer leaves
// the context unchanged. A new observer replaces the previous one.
// A panic in the observer is isolated from the dial.
func WithTrace(ctx context.Context, observe func(context.Context, Event)) context.Context {
	if observe == nil {
		return ctx
	}
	return context.WithValue(ctx, traceKey{}, trace{observe: observe, round: 1})
}

func traceOf(ctx context.Context) trace {
	tr, _ := ctx.Value(traceKey{}).(trace)
	return tr
}

// Attempt reports one dialer's progress. Its zero value does nothing.
type Attempt struct {
	trace    trace
	protocol Protocol
}

// StartAttempt reports the start of a concrete transport attempt. A custom
// dialer can pass ProtocolUnset. Wrappers leave reporting to the dialer.
func StartAttempt(ctx context.Context, protocol Protocol) Attempt {
	if !protocol.Valid() {
		protocol = ProtocolUnset
	}
	a := Attempt{trace: traceOf(ctx), protocol: protocol}
	a.trace.emit(ctx, Event{Kind: EventAttempt, Protocol: protocol}, nil)
	return a
}

// Authentication reports a credential offer without its value or account.
func (a Attempt) Authentication(ctx context.Context, peer Peer, method AuthMethod) {
	if peer.Valid() && method.Valid() {
		a.trace.emit(ctx, Event{Kind: EventAuthentication, Protocol: a.protocol, Peer: peer, Method: method}, nil)
	}
}

// End reports exactly the outcome supplied by the dialer. Call it once
// before returning the connection or error.
func (a Attempt) End(ctx context.Context, err error) {
	kind := EventConnected
	if err != nil {
		kind = EventFailed
	}
	a.trace.emit(ctx, Event{Kind: kind, Protocol: a.protocol}, err)
}

// Handoff ends an attempt that transfers an open stream to its caller.
// Until the final observer returns, the caller has no way to close it.
// On failure the dialer remains responsible for its own cleanup.
func (a Attempt) Handoff(ctx context.Context, stream io.Closer, err error) {
	if a.trace.observe == nil {
		return
	}
	returned := false
	defer func() {
		if !returned && err == nil && !extension.Nil(stream) {
			_ = stream.Close()
		}
	}()
	a.End(ctx, err)
	returned = true
}

// nextRound scopes a retry to its own context. Concurrent or subsequent
// dials using the original context always begin in the first round.
func nextRound(ctx context.Context, offset int, err error) context.Context {
	tr := traceOf(ctx)
	if tr.observe == nil {
		return ctx
	}
	tr.round += offset
	ctx = context.WithValue(ctx, traceKey{}, tr)
	tr.emit(ctx, Event{Kind: EventRetry}, err)
	return ctx
}

func (tr trace) emit(ctx context.Context, ev Event, err error) {
	if tr.observe == nil {
		return
	}
	ev.Attempt = tr.round
	if err != nil {
		ev.Code = failure.Primary(err)
		if !ev.Code.Valid() {
			ev.Code = failure.CodeInternal
		}
		ev.Reason = extension.DialReason(err)
	}
	defer func() { _ = recover() }()
	tr.observe(ctx, ev)
}
