package bootstrap

import (
	"context"
	"errors"
	"os"
	"sync"

	"github.com/gatework/net-connector/connector"
	"github.com/gatework/net-connector/transport/ssh"
	nboot "github.com/gatework/netops/bootstrap"
	"github.com/gatework/netops/device"
	"github.com/gatework/netops/failure"
	"github.com/gatework/netops/ops"
)

// FromEnvironment resolves credentials only when online access is needed.
func FromEnvironment(ctx context.Context, env nboot.Env, profile nboot.Environment) (*connector.Dialer, error) {
	effective, err := env.LoadCredentials(ctx, env.ConfigPath(), profile.EnvFile, false)
	if err != nil {
		code := failure.CodeInvalid
		if errors.Is(err, os.ErrNotExist) {
			code = failure.CodeNoCreds
		}
		return nil, failure.Wrap(code, "load environment credentials", err)
	}
	s := profile.SSH
	return SSH(ssh.Options{KnownHosts: s.KnownHosts, HostKeys: ssh.Policy(s.HostKeyPolicy), Jump: s.Jump, Timeout: s.LoginTimeout, Legacy: s.Legacy}, s.ConnectRetries, connector.Options{Port: s.Port, Timeout: s.CommandTimeout}, effective)
}

// EnvironmentPort opens runtime sessions for one network profile. Creating it
// does not open files or contact a device. Failed setup is retried on a later read.
func EnvironmentPort(env nboot.Env, profile nboot.Environment) ops.Dialer {
	return &environmentConnection{env: env, profile: profile}
}

type environmentConnection struct {
	env       nboot.Env
	profile   nboot.Environment
	mu        sync.Mutex
	transport *connector.Dialer
}

func (c *environmentConnection) CanConnect(ctx context.Context, d device.Device) bool {
	dialer, err := c.dialer(ctx)
	if err != nil {
		// Let Open report a configuration error under its own code.
		return ctx.Err() == nil && failure.Primary(err) != failure.CodeNoCreds
	}
	return dialer.CanConnect(ctx, d)
}

func (c *environmentConnection) Open(ctx context.Context, d device.Device, run func(context.Context, ops.Session) error) (error, error) {
	dialer, err := c.dialer(ctx)
	if err != nil {
		return err, nil
	}
	return dialer.Port().Open(ctx, d, run)
}

func (c *environmentConnection) dialer(ctx context.Context) (*connector.Dialer, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if c.transport != nil {
		return c.transport, nil
	}
	d, err := FromEnvironment(ctx, c.env, c.profile)
	if err == nil {
		c.transport = d
	}
	return d, err
}
