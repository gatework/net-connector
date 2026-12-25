package bootstrap

import (
	"cmp"
	"context"
	"errors"
	"maps"
	"os"
	"slices"
	"sync"

	"github.com/gatework/expect/record"
	"github.com/gatework/net-connector/connector"
	"github.com/gatework/net-connector/transport/ssh"
	nboot "github.com/gatework/netops/bootstrap"
	"github.com/gatework/netops/device"
	"github.com/gatework/netops/failure"
	"github.com/gatework/netops/ops"
	"github.com/gatework/netops/store/environment"
)

// EnvironmentOption adds an application policy or observer to a profile.
type EnvironmentOption func(*environmentOptions)

type environmentOptions struct {
	policies []connector.Policy
	observe  connector.Observer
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

// FromEnvironment resolves credentials for online access. Sessions record
// in the selected environment database unless
// EXPECT_RECORD_DIR overrides it. EXPECT_RECORD=off disables recording.
func FromEnvironment(ctx context.Context, env nboot.Env, profile nboot.Environment, opts ...EnvironmentOption) (*connector.Dialer, error) {
	effective, err := env.LoadCredentials(ctx, env.ConfigPath(), profile.EnvFile, false)
	if err != nil {
		code := failure.CodeInvalid
		if errors.Is(err, os.ErrNotExist) {
			code = failure.CodeNoCreds
		}
		return nil, failure.Wrap(code, "load environment credentials", err)
	}
	recorder, err := environmentRecorder(env, profile.Name, effective)
	if err != nil {
		return nil, err
	}
	var hooks environmentOptions
	for _, opt := range opts {
		if opt != nil {
			opt(&hooks)
		}
	}
	s := profile.SSH
	return SSH(ssh.Options{KnownHosts: s.KnownHosts, HostKeys: ssh.Policy(s.HostKeyPolicy), Jump: s.Jump, Timeout: s.LoginTimeout, Legacy: s.Legacy}, s.ConnectRetries, connector.Options{Port: s.Port, Timeout: s.CommandTimeout, Recorder: recorder, Policies: hooks.policies, Observe: hooks.observe}, effective)
}

// Resolve the application's effective recording settings before constructing
// the recorder: construction also applies retention to the selected directory.
func environmentRecorder(env nboot.Env, name string, effective map[string]string) (*record.Recorder, error) {
	cfg, err := record.ParseConfig(effective)
	if err != nil {
		return nil, err
	}
	env.Home = cmp.Or(env.Home, effective["HOME"])
	cfg.Home = cmp.Or(effective["HOME"], env.Home)
	if cfg.Enabled && cfg.Dir == "" {
		env.App = cmp.Or(env.App, "net-connector")
		name = cmp.Or(name, env.Environ["GATEWORK_ENVIRONMENT"], "default")
		path, err := environment.Path(env.DataRoot(), name)
		if err != nil {
			return nil, failure.New(failure.CodeInvalid, "resolve environment recording directory")
		}
		cfg.OpenSink = environment.TranscriptSink(path, name, env.App, cfg.MaxAge)
	}
	return record.New(cfg)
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
