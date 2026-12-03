package bootstrap

import (
	"bufio"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"testing"
	"time"

	gssh "github.com/gliderlabs/ssh"

	"github.com/gatework/net-connector/connector"
	nboot "github.com/gatework/netops/bootstrap"
	"github.com/gatework/netops/cache"
	"github.com/gatework/netops/device"
	"github.com/gatework/netops/store"
	"github.com/gatework/netops/store/archive"
	"github.com/gatework/netops/store/backup"
	"github.com/gatework/netops/store/environment"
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

func TestFromEnvironmentRecordingDestination(t *testing.T) {
	t.Parallel()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	server := &gssh.Server{
		PasswordHandler: func(_ gssh.Context, password string) bool { return password == "fixture" },
		Handler: func(sess gssh.Session) {
			if _, err := io.WriteString(sess, "<core-1>"); err != nil {
				return
			}
			lines := bufio.NewScanner(sess)
			for lines.Scan() {
				if lines.Text() == "quit" {
					return
				}
				if _, err := fmt.Fprintf(sess, "%s\r\n<core-1>", lines.Text()); err != nil {
					return
				}
			}
		},
	}
	go func() { _ = server.Serve(ln) }()
	t.Cleanup(func() { _ = server.Close() })
	addr := netip.MustParseAddrPort(ln.Addr().String())
	for _, tc := range []struct {
		app, network, fileDir, processDir, record string
	}{
		{"baseline", "prod", "", "", "on"},
		{"wireless", "prod", "", "", "on"},
		{"wireless", "lab", "", "", "on"},
		{"baseline", "lab", "~/from-file", "", "on"},
		{"baseline", "lab", "~/from-file", "~/override", "on"},
		{"wireless", "lab", "", "", "off"},
	} {
		t.Run(tc.app+"/"+tc.network+"/"+tc.record, func(t *testing.T) {
			t.Parallel()
			home := t.TempDir()
			env := nboot.Env{App: tc.app, Home: home, Environ: map[string]string{
				"GATEWORK_DATA_HOME": filepath.Join(home, "data"), "EXPECT_RECORD_FORMATS": "log",
				"EXPECT_RECORD": tc.record, "NC_DEVICE_USERNAME": "operator", "NC_DEVICE_PASSWORD": "fixture",
			}}
			profile := nboot.Environment{Name: tc.network, EnvFile: filepath.Join(home, "credentials"),
				SSH: nboot.SSHSettings{KnownHosts: filepath.Join(home, "known_hosts"), HostKeyPolicy: "accept-new", Port: int(addr.Port())}}
			if err := os.WriteFile(profile.EnvFile, []byte("EXPECT_RECORD_DIR="+tc.fileDir+"\n"), 0600); err != nil {
				t.Fatal(err)
			}
			want := filepath.Join(env.ToolDir(tc.network), "recordings")
			if tc.fileDir != "" {
				want = filepath.Join(home, "from-file")
			}
			if tc.processDir != "" {
				env.Environ["EXPECT_RECORD_DIR"] = tc.processDir
				want = filepath.Join(home, "override")
			}
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			dialer, err := FromEnvironment(ctx, env, profile)
			if err != nil {
				t.Fatal(err)
			}
			d := device.Device{ID: "test", Mgmt: addr.Addr(), Platform: "h3c"}.Normalize()
			opErr, closeErr := dialer.Open(ctx, d, func(context.Context, *connector.Session) error { return nil })
			if opErr != nil || closeErr != nil {
				t.Fatal(opErr, closeErr)
			}
			if tc.fileDir == "" && tc.processDir == "" {
				dbPath := filepath.Join(env.DataRoot(), tc.network+".sqlite")
				if tc.record == "off" {
					if _, statErr := os.Stat(dbPath); !errors.Is(statErr, os.ErrNotExist) {
						t.Fatalf("disabled recording opened %s: %v", dbPath, statErr)
					}
				} else {
					var count int
					err := environment.Read(ctx, dbPath, func(db *sql.DB) error {
						return db.QueryRowContext(ctx, "SELECT count(*) FROM private_transcripts WHERE module=? AND format='log' AND sha256 IS NOT NULL", tc.app).Scan(&count)
					})
					if err != nil || count != 1 {
						t.Fatalf("completed database recordings: %d, %v", count, err)
					}
				}
				return
			}
			files, err := filepath.Glob(filepath.Join(want, "*", "*.log"))
			if err != nil || (tc.record == "on" && len(files) != 1) || (tc.record == "off" && len(files) != 0) {
				t.Fatalf("record=%s files under %s: %v, %v", tc.record, want, files, err)
			}
		})
	}
}

func TestOfflineConfigurationReadsVerifiedEnvironment(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	root := t.TempDir()
	env := nboot.Env{Home: root}
	profile := nboot.Environment{Name: "campus", Inventory: filepath.Join(root, "devices.yml"), CacheDir: filepath.Join(root, "legacy"), ConfigTTL: time.Hour}
	if err := os.WriteFile(profile.Inventory, []byte("devices:\n- {id: fw1, mgmt: 192.0.2.4, platform: hillstone}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	configs, err := OpenConfigurations(ctx, env, profile)
	if err != nil {
		t.Fatal(err)
	}
	d, ok := configs.Inventory.ByAddr(netip.MustParseAddr("192.0.2.4"))
	if !ok {
		t.Fatal("fixture device missing")
	}
	batch, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err = backup.Begin(ctx, batch, []device.Device{d}); err != nil {
		t.Fatal(err)
	}
	first := time.Now().UTC().Add(-time.Hour)
	raw := "hostname fw1\r\n"
	row, err := backup.Save(ctx, batch, d, []byte(raw), first, cache.SourceCollected)
	if err != nil {
		t.Fatal(err)
	}
	if err = backup.Finish(ctx, batch, []backup.FileReceipt{row}); err != nil {
		t.Fatal(err)
	}
	if _, err = environment.PublishBackup(ctx, env.DataRoot(), profile.Name, "firemon", batch.Root(), first, first); err != nil {
		t.Fatal(err)
	}
	obs, err := configs.Read(ctx, d, cache.ModeOffline)
	if err != nil || obs.Text != raw || !obs.RecordedAt.Equal(first) || !obs.Cached || obs.Receipt.Source != cache.SourceStored {
		t.Fatalf("unexpected environment observation: %v %+v", err, obs)
	}
	if _, err = os.Stat(profile.CacheDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("offline read created legacy storage: %v", err)
	}
	other := d.Clone()
	other.Labels = map[string]string{"view": "wrong"}
	if _, err = configs.Read(ctx, other, cache.ModeOffline); err == nil {
		t.Fatal("crossed configuration view")
	}
	legacy, err := archive.Open(filepath.Join(profile.CacheDir, "configurations"))
	if err != nil {
		t.Fatal(err)
	}
	_, err = legacy.Observe(ctx, d, "", cache.ModeLive, time.Hour, func(context.Context) (string, error) { return "newer", nil })
	if err != nil {
		t.Fatal(err)
	}
	obs, err = configs.Read(ctx, d, cache.ModeOffline)
	if err != nil || obs.Text != "newer" {
		t.Fatalf("hid newer legacy observation: %v", err)
	}
}
