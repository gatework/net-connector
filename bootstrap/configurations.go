package bootstrap

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"time"

	"github.com/gatework/net-connector/connector"
	nboot "github.com/gatework/netops/bootstrap"
	"github.com/gatework/netops/cache"
	"github.com/gatework/netops/capture"
	"github.com/gatework/netops/device"
	"github.com/gatework/netops/failure"
	"github.com/gatework/netops/inventory"
	"github.com/gatework/netops/store/archive"
	"github.com/gatework/netops/store/snapshot"
)

// Configurations reads verified running configurations using one network profile.
type Configurations struct {
	connection *environmentConnection
	Inventory  *device.Inventory
	archive    *archive.Archive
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
	return &Configurations{Inventory: inv, archive: a, connection: &environmentConnection{profile: profile, env: env}}, nil
}

// Read resolves one inventory member under the selected policy.
func (c *Configurations) Read(ctx context.Context, d device.Device, mode cache.Mode) (archive.Observation, error) {
	obs, _, err := c.read(ctx, d, mode, nil)
	return obs, err
}

// Collect opens one inventory device for its verified configuration and any
// dependent runtime probes. The configuration remains usable if a probe fails.
func (c *Configurations) Collect(ctx context.Context, d device.Device, probe func(context.Context, *connector.Session, string) (capture.Capture, error)) (capture.Capture, error) {
	_, out, err := c.read(ctx, d, cache.ModeLive, probe)
	if len(out.Outputs) > 0 {
		persist, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		raw, saveErr := snapshot.OpenDevice(c.connection.profile.CacheDir, d)
		if saveErr == nil {
			saveErr = raw.MergeCommands(persist, out)
		}
		if saveErr != nil {
			err = errors.Join(err, failure.Wrap(failure.CodeStorage, "save runtime observations", saveErr))
		}
	}
	return out, err
}

func (c *Configurations) read(ctx context.Context, d device.Device, mode cache.Mode, probe func(context.Context, *connector.Session, string) (capture.Capture, error)) (archive.Observation, capture.Capture, error) {
	member, ok := c.Inventory.ByAddr(d.Mgmt)
	if !ok || member.ID != d.ID || member.Platform != d.Platform || member.Labels["view"] != d.Labels["view"] {
		return archive.Observation{}, capture.Capture{}, fmt.Errorf("device %s is outside the selected inventory or view", d.Mgmt)
	}
	var raw capture.Capture
	var probeErr error
	obs, err := c.archive.ObserveSession(ctx, member, member.Labels["view"], mode, c.connection.profile.ConfigTTL, func(ctx context.Context) (archive.ReadResult, error) {
		dialer, err := c.connection.dialer(ctx)
		if err != nil {
			return archive.ReadResult{}, err
		}
		var result archive.ReadResult
		opErr, closeErr := dialer.Open(ctx, member, func(ctx context.Context, s *connector.Session) error {
			var readErr error
			result.Text, raw, readErr = s.ConfigCapture(ctx)
			if readErr != nil {
				return readErr
			}
			result.ObservedAt = raw.RecordedAt()
			if probe != nil {
				var rest capture.Capture
				rest, probeErr = probe(ctx, s, result.Text)
				raw.Outputs = append(raw.Outputs, rest.Outputs...)
			}
			return nil
		})
		result.CloseErr = closeErr
		return result, opErr
	})
	return obs, raw, errors.Join(err, probeErr)
}
