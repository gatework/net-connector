package profiles

import (
	"context"

	"github.com/gatework/netops/v2/config"
)

// WithVersionDialects supplies the same syntax rules to every evidence writer.
func WithVersionDialects(ctx context.Context) context.Context {
	return config.WithVersionDialect(ctx, VersionDialect)
}

// VersionDialect leaves unrecognized platforms on byte-for-byte comparison.
func VersionDialect(platform string) config.Dialect {
	switch platform {
	case "h3c", "h3c_wireless", "huawei":
		return Comware()
	case "cisco_ios", "cisco_nxos", "centec", "hillstone":
		return Cisco()
	}
	return config.Dialect{}
}
