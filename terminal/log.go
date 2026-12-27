package terminal

import (
	"context"
	"log/slog"
)

// The stream engine cannot distinguish login replies from ordinary sends.
// Keep lifecycle and timing metadata, without exposing lengths, rule names
// or diagnostic tails. Preserve the application logger's own attributes.
type streamLog struct{ slog.Handler }

func streamAttr(key string) bool {
	switch key {
	case "session", "op", "scope", "err_class", "cause", "close_err", "duration", "lifetime",
		"waited", "idle_for", "timeout", "waits", "failures", "charset", "terminal_filter":
		return true
	}
	return false
}

func (h streamLog) Handle(ctx context.Context, r slog.Record) error {
	out := slog.NewRecord(r.Time, r.Level, r.Message, r.PC)
	r.Attrs(func(a slog.Attr) bool {
		if streamAttr(a.Key) {
			out.AddAttrs(a)
		}
		return true
	})
	return h.Handler.Handle(ctx, out)
}

func (h streamLog) WithAttrs(attrs []slog.Attr) slog.Handler {
	var safe []slog.Attr
	for _, a := range attrs {
		if streamAttr(a.Key) {
			safe = append(safe, a)
		}
	}
	if len(safe) == 0 {
		return h
	}
	return streamLog{h.Handler.WithAttrs(safe)}
}

func (h streamLog) WithGroup(name string) slog.Handler {
	return streamLog{h.Handler.WithGroup(name)}
}
