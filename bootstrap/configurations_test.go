package bootstrap

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	nboot "github.com/gatework/netops/bootstrap"
)

func TestDialerRetriesWithCurrentContext(t *testing.T) {
	dir := t.TempDir()
	profile := nboot.Environment{Inventory: filepath.Join(dir, "devices.yml"), CacheDir: dir, EnvFile: filepath.Join(dir, "credentials")}
	if err := os.WriteFile(profile.Inventory, []byte("devices: []"), 0600); err != nil {
		t.Fatal(err)
	}
	open, cancel := context.WithCancel(t.Context())
	c, err := OpenConfigurations(open, nboot.Env{Home: dir}, profile)
	cancel()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.connection.dialer(open); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled read: %v", err)
	}
	if _, err := c.connection.dialer(t.Context()); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing credentials: %v", err)
	}
	if err := os.WriteFile(profile.EnvFile, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := c.connection.dialer(t.Context()); err != nil {
		t.Fatalf("retry: %v", err)
	}
}
