package bootstrap

import (
	"context"
	"errors"
	"maps"
	"os"
	"slices"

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
	identity connector.IdentityPolicy
	policies []connector.Policy
	observe  connector.Observer
	recorder func(map[string]string) (terminal.Recorder, error)
}

// WithIdentity sets the device hostname verification policy.
func WithIdentity(policy connector.IdentityPolicy) EnvironmentOption {
	return func(o *environmentOptions) { o.identity = policy }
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

// WithRecorder opens an application recording for ordinary device sessions.
// Passing nil disables recording. Deployments pinned with WithCredentialFile
// always suppress session recordings.
func WithRecorder(open terminal.Recorder) EnvironmentOption {
	return func(o *environmentOptions) {
		o.recorder = func(map[string]string) (terminal.Recorder, error) { return open, nil }
	}
}

// WithRecorderProvider lets an application use the same merged settings as
// the dialer while keeping offline reads free of credential and recording I/O.
// A provider receives a private copy of ordinary settings, never pinned
// deployment credentials. A nil provider or nil opener disables recording.
// The last recorder option wins.
func WithRecorderProvider[T terminal.Recording](provider func(map[string]string) (func(string) (T, error), error)) EnvironmentOption {
	if provider == nil {
		return WithRecorder(nil)
	}
	return func(o *environmentOptions) {
		o.recorder = func(env map[string]string) (terminal.Recorder, error) {
			open, err := provider(maps.Clone(env))
			return terminal.RecordWith(open), err
		}
	}
}

// FromEnvironment resolves credentials for online access.
func FromEnvironment(ctx context.Context, env nboot.Env, profile nboot.Environment, opts ...EnvironmentOption) (*connector.Dialer, error) {
	if pinned, ok := nboot.PinnedCredentials(ctx); ok {
		return environmentDialer(profile, pinned, opts, true)
	}
	effective, err := env.LoadCredentials(ctx, env.ConfigPath(), profile.EnvFile, false)
	if err != nil {
		code := failure.CodeInvalid
		if errors.Is(err, os.ErrNotExist) {
			code = failure.CodeNoCreds
		}
		return nil, failure.Wrap(code, "load environment credentials", err)
	}
	return environmentDialer(profile, effective, opts, false)
}

func environmentDialer(profile nboot.Environment, effective map[string]string, opts []EnvironmentOption, pinned bool) (*connector.Dialer, error) {
	var hooks environmentOptions
	for _, opt := range opts {
		if opt != nil {
			opt(&hooks)
		}
	}
	// Pinned deployments retain the native receipt only. Their credentials
	// must never reach an application recorder provider.
	var recorder terminal.Recorder
	if !pinned && hooks.recorder != nil {
		var err error
		recorder, err = hooks.recorder(effective)
		if err != nil {
			return nil, failure.Wrap(failure.CodeInvalid, "configure recording", err)
		}
	}
	s := profile.SSH
	return SSH(ssh.Options{
		KnownHosts: s.KnownHosts, HostKeys: ssh.Policy(s.HostKeyPolicy),
		Jump: s.Jump, Timeout: s.LoginTimeout, Legacy: s.Legacy,
	}, s.ConnectRetries, connector.Options{
		Port: s.Port, Timeout: s.CommandTimeout, Recorder: recorder,
		Identity: hooks.identity, Policies: hooks.policies, Observe: hooks.observe,
	}, effective)
}

// EnvironmentPort opens runtime sessions for one network profile. Creating it
// does not open files or contact a device. The first successful ordinary setup
// is shared. Each invocation pinned with WithCredentialFile uses a private
// dialer and bypasses the ordinary cache.
func EnvironmentPort(env nboot.Env, profile nboot.Environment, opts ...EnvironmentOption) ops.Dialer {
	return newEnvironmentConnection(env, profile, opts...)
}

type environmentConnection struct {
	env      nboot.Env
	profile  nboot.Environment
	opts     []EnvironmentOption
	setup    chan struct{}
	ordinary *connector.Dialer
}

// Keep the environment selected at construction while deferring file I/O.
func newEnvironmentConnection(env nboot.Env, profile nboot.Environment, opts ...EnvironmentOption) *environmentConnection {
	env.Environ = maps.Clone(env.Environ)
	return &environmentConnection{env: env, profile: profile, opts: slices.Clone(opts), setup: make(chan struct{}, 1)}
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
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if pinned, ok := nboot.PinnedCredentials(ctx); ok {
		return environmentDialer(c.profile, pinned, c.opts, true)
	}
	// Serialize lazy setup without making a cancelled caller wait for I/O.
	select {
	case c.setup <- struct{}{}:
		defer func() { <-c.setup }()
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if c.ordinary != nil {
		return c.ordinary, nil
	}
	d, err := FromEnvironment(ctx, c.env, c.profile, c.opts...)
	if err == nil {
		c.ordinary = d
	}
	return d, err
}
