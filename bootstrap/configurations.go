package bootstrap

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"sync"

	"github.com/gatework/net-connector/connector"
	nboot "github.com/gatework/netops/bootstrap"
	"github.com/gatework/netops/cache"
	"github.com/gatework/netops/capture"
	"github.com/gatework/netops/device"
	"github.com/gatework/netops/inventory"
	"github.com/gatework/netops/store/archive"
	"github.com/gatework/netops/store/snapshot"
)

// Configurations reads verified running configurations using one network profile.
type Configurations struct {
	Inventory *device.Inventory
	archive   *archive.Archive
	profile   nboot.Environment
	env       nboot.Env
	mu        sync.Mutex
	transport *connector.Dialer
}

// OpenConfigurations loads only local inventory and storage. Credentials and
// the SSH transport are resolved on the first online read.
func OpenConfigurations(ctx context.Context, env nboot.Env, profile nboot.Environment) (*Configurations, error) {
	inv, err := inventory.ReadFile(ctx, profile.Inventory)
	if err != nil {
		return nil, err
	}
	a, err := archive.Open(filepath.Join(profile.CacheDir, "configurations"))
	if err != nil {
		return nil, err
	}
	return &Configurations{Inventory: inv, archive: a, profile: profile, env: env}, nil
}

// Read resolves one inventory member under the selected policy.
func (c *Configurations) Read(ctx context.Context, d device.Device, mode cache.Mode) (archive.Observation, error) {
	member, ok := c.Inventory.ByAddr(d.Mgmt)
	if !ok || member.ID != d.ID || member.Platform != d.Platform {
		return archive.Observation{}, fmt.Errorf("device %s is outside the selected inventory", d.Mgmt)
	}
	return c.archive.Observe(ctx, member, member.Labels["view"], mode, c.profile.ConfigTTL, func(ctx context.Context) (string, error) {
		dialer, err := c.dialer(ctx)
		if err != nil {
			return "", err
		}
		var text string
		op, closeErr := dialer.Open(ctx, member, func(ctx context.Context, s *connector.Session) error {
			var err error
			text, err = s.Config(ctx)
			return err
		})
		return text, errors.Join(op, closeErr)
	})
}

// Collect opens one inventory device for its verified configuration and any
// dependent runtime probes. The configuration remains usable if a probe fails.
func (c *Configurations) Collect(ctx context.Context, d device.Device, probe func(context.Context, *connector.Session, string) (capture.Capture, error)) (capture.Capture, error) {
	member, ok := c.Inventory.ByAddr(d.Mgmt)
	if !ok || member.ID != d.ID || member.Platform != d.Platform {
		return capture.Capture{}, fmt.Errorf("device %s is outside the selected inventory", d.Mgmt)
	}
	dialer, err := c.dialer(ctx)
	if err != nil {
		return capture.Capture{}, err
	}
	var out capture.Capture
	op, closed := dialer.Open(ctx, member, func(ctx context.Context, s *connector.Session) error {
		obs, err := c.archive.Observe(ctx, member, member.Labels["view"], cache.ModeLive, c.profile.ConfigTTL, func(ctx context.Context) (string, error) {
			var text string
			var err error
			text, out, err = s.ConfigCapture(ctx)
			return text, err
		})
		if err != nil || probe == nil {
			return err
		}
		rest, err := probe(ctx, s, obs.Text)
		out.Outputs = append(out.Outputs, rest.Outputs...)
		return err
	})
	var persistErr error
	if len(out.Outputs) > 0 {
		var raw *snapshot.Store
		raw, persistErr = snapshot.OpenDevice(c.profile.CacheDir, member)
		if persistErr == nil {
			_, persistErr = raw.Merge(ctx, out)
		}
	}
	return out, errors.Join(op, closed, persistErr)
}

func (c *Configurations) dialer(ctx context.Context) (*connector.Dialer, error) {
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
