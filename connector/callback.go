package connector

import (
	"context"
	"time"
)

type correlationKey struct{}

// WithCorrelationID attaches a non-secret caller identifier to Check and
// Event. Only 1–64 ASCII letters, digits, dots, hyphens and underscores are
// accepted. An empty or invalid identifier clears any inherited identifier.
func WithCorrelationID(ctx context.Context, id string) context.Context {
	if len(id) > 64 {
		id = ""
	}
	for _, r := range id {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '_' || r == '.') {
			id = ""
			break
		}
	}
	return context.WithValue(ctx, correlationKey{}, id)
}

func correlationID(ctx context.Context) string {
	id, _ := ctx.Value(correlationKey{}).(string)
	return id
}

// Keep the actual deadline and cancellation channel. Embedding a Context
// would also expose private values and cancellation causes via formatting,
// Value or unwrapping. Hooks must never inherit this authority.
type callbackContext struct {
	deadline time.Time
	timed    bool
	done     <-chan struct{}
	err      func() error
}

func newCallbackContext(ctx context.Context) *callbackContext {
	deadline, timed := ctx.Deadline()
	return &callbackContext{deadline: deadline, timed: timed, done: ctx.Done(), err: ctx.Err}
}

// A preview or another event in this operation can reuse the same
// value-free view. Nested command deadlines must remain observable.
func callbackFor(ctx context.Context) context.Context {
	deadline, timed := ctx.Deadline()
	done := ctx.Done()
	if op := current(ctx); op != nil && op.callback != nil {
		c := op.callback
		if c.done == done && c.timed == timed && c.deadline.Equal(deadline) {
			return c
		}
	}
	return newCallbackContext(ctx)
}

func (c *callbackContext) Deadline() (time.Time, bool) { return c.deadline, c.timed }
func (c *callbackContext) Done() <-chan struct{}       { return c.done }
func (c *callbackContext) Err() error                  { return c.err() }
func (*callbackContext) Value(any) any                 { return nil }
