package bootstrap

import (
	"context"

	"github.com/gatework/net-connector/connector"
	"github.com/gatework/net-connector/transport/ssh"
	nboot "github.com/gatework/netops/bootstrap"
)

// FromEnvironment resolves credentials only when online access is needed.
func FromEnvironment(ctx context.Context, env nboot.Env, profile nboot.Environment) (*connector.Dialer, error) {
	effective, err := env.LoadCredentials(ctx, env.ConfigPath(), profile.EnvFile, false)
	if err != nil {
		return nil, err
	}
	s := profile.SSH
	return SSH(ssh.Options{KnownHosts: s.KnownHosts, HostKeys: ssh.Policy(s.HostKeyPolicy), Jump: s.Jump, Timeout: s.LoginTimeout, Legacy: s.Legacy}, s.ConnectRetries, connector.Options{Port: s.Port, Timeout: s.CommandTimeout}, effective)
}
