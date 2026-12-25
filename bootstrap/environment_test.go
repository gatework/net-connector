package bootstrap_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/gatework/net-connector/bootstrap"
	nboot "github.com/gatework/netops/bootstrap"
	"github.com/gatework/netops/device"
)

func TestEnvironmentPortSnapshotsSettings(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	env := nboot.Env{Home: dir, Environ: map[string]string{
		"EXPECT_RECORD": "off", "NC_DEVICE_USERNAME": "operator", "NC_DEVICE_PASSWORD": "fixture",
	}}
	profile := nboot.Environment{EnvFile: filepath.Join(dir, "credentials")}
	port := bootstrap.EnvironmentPort(env, profile)
	delete(env.Environ, "NC_DEVICE_USERNAME")
	// Files are still loaded lazily, but the selected environment is fixed.
	if err := os.WriteFile(profile.EnvFile, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if !port.CanConnect(t.Context(), device.Device{Platform: "cisco_ios"}) {
		t.Fatal("caller mutation changed the selected environment")
	}
}
