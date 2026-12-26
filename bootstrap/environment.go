package bootstrap

import (
	"context"
	"errors"
	"maps"
	"os"
	"slices"
	"sync"

	"github.com/gatework/net-connector/connector"
	"github.com/gatework/net-connector/terminal"
	"github.com/gatework/net-connector/transport/ssh"
	nboot "github.com/gatework/netops/bootstrap"
	"github.com/gatework/netops/device"
	"github.com/gatework/netops/failure"
	"github.com/gatework/netops/ops"
)

// EnvironmentOption adds application configuration to a profile.
type EnvironmentOption func(*environmentOptions)

type environmentOptions struct {
	policies []connector.Policy
	observe  connector.Observer
	recorder terminal.Recorder
}

// WithPolicies appends vetoes in order. The input slice is copied immediately.
func WithPolicies(policies ...connector.Policy) EnvironmentOption {
	snapshot := slices.Clone(policies)
	return func(o *environmentOptions) { o.policies = append(o.policies, snapshot...) }
}

// WithObserver installs a synchronous metadata observer. The last one wins.
func WithObserver(observe connector.Observer) EnvironmentOption {
	return func(o *environmentOptions) { o.observe = observe }
}

// WithRecorder opens a redacted recording for each device session.
// The application owns recording policy. Passing nil disables recording.
func WithRecorder(open terminal.Recorder) EnvironmentOption {
	return func(o *environmentOptions) { o.recorder = open }
}

// FromEnvironment resolves credentials for online access.
func FromEnvironment(ctx context.Context, env nboot.Env, profile nboot.Environment, opts ...EnvironmentOption) (*connector.Dialer, error) {
	effective, err := env.LoadCredentials(ctx, env.ConfigPath(), profile.EnvFile, false)
	if err != nil {
		code := failure.CodeInvalid
		if errors.Is(err, os.ErrNotExist) {
			code = failure.CodeNoCreds
		}
		return nil, failure.Wrap(code, "load environment credentials", err)
	}
	var hooks environmentOptions
	for _, opt := range opts {
		if opt != nil {
			opt(&hooks)
		}
	}
	s := profile.SSH
	return SSH(ssh.Options{KnownHosts: s.KnownHosts, HostKeys: ssh.Policy(s.HostKeyPolicy), Jump: s.Jump, Timeout: s.LoginTimeout, Legacy: s.Legacy}, s.ConnectRetries, connector.Options{Port: s.Port, Timeout: s.CommandTimeout, Recorder: hooks.recorder, Policies: hooks.policies, Observe: hooks.observe}, effective)
}

// EnvironmentPort opens runtime sessions for one network profile. Creating it
// does not open files or contact a device. Failed setup is retried on a later read.
func EnvironmentPort(env nboot.Env, profile nboot.Environment, opts ...EnvironmentOption) ops.Dialer {
	return newEnvironmentConnection(env, profile, opts...)
}

type environmentConnection struct {
	env       nboot.Env
	profile   nboot.Environment
	opts      []EnvironmentOption
	mu        sync.Mutex
	transport *connector.Dialer
}

// Keep the environment selected at construction while deferring file I/O.
func newEnvironmentConnection(env nboot.Env, profile nboot.Environment, opts ...EnvironmentOption) *environmentConnection {
	env.Environ = maps.Clone(env.Environ)
	return &environmentConnection{env: env, profile: profile, opts: slices.Clone(opts)}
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
	d, err := FromEnvironment(ctx, c.env, c.profile, c.opts...)
	if err == nil {
		c.transport = d
	}
	return d, err
}
