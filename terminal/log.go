package terminal

import (
	"context"
	"log/slog"
)

// The stream engine cannot distinguish login replies from ordinary sends.
// Keep lifecycle and timing metadata, without exposing lengths, rule names
// or diagnostic tails. Preserve the application logger's own attributes.
type streamLog struct{ slog.Handler }

func (h streamLog) Handle(ctx context.Context, r slog.Record) error {
	out := slog.NewRecord(r.Time, r.Level, r.Message, r.PC)
	r.Attrs(func(a slog.Attr) bool {
		switch a.Key {
		case "op", "scope", "err_class", "cause", "close_err", "duration", "lifetime",
			"waited", "idle_for", "timeout", "waits", "failures", "charset", "terminal_filter":
			out.AddAttrs(a)
		}
		return true
	})
	return h.Handler.Handle(ctx, out)
}

func (h streamLog) WithAttrs(attrs []slog.Attr) slog.Handler {
	return streamLog{h.Handler.WithAttrs(attrs)}
}

func (h streamLog) WithGroup(name string) slog.Handler {
	return streamLog{h.Handler.WithGroup(name)}
}
