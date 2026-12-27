package extension

import "context"

type configurationKey struct{}

// ForConfiguration marks a verified driver configuration read. Only that
// private acquisition preserves original renderings for backup and replay.
func ForConfiguration(ctx context.Context) context.Context {
	return context.WithValue(ctx, configurationKey{}, true)
}

// Configuration reports whether the connector is executing a configuration plan.
func Configuration(ctx context.Context) bool {
	enabled, _ := ctx.Value(configurationKey{}).(bool)
	return enabled
}
