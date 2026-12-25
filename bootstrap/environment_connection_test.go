package bootstrap_test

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

	"github.com/gatework/net-connector/bootstrap"
	"github.com/gatework/net-connector/connector"
	nboot "github.com/gatework/netops/bootstrap"
	"github.com/gatework/netops/device"
	"github.com/gatework/netops/failure"
	"github.com/gatework/netops/ops"
	"github.com/gatework/netops/store/environment"
)

func TestDialerRetriesWithCurrentContext(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	profile := nboot.Environment{EnvFile: filepath.Join(dir, "credentials")}
	env := nboot.Env{Home: dir, Environ: map[string]string{
		"EXPECT_RECORD": "off", "NC_DEVICE_USERNAME": "operator", "NC_DEVICE_PASSWORD": "fixture",
	}}
	port := bootstrap.EnvironmentPort(env, profile)
	// An unsupported platform reaches the registry only after successful
	// credential setup, and cannot initiate a network connection.
	d := device.Device{Platform: "unknown"}
	run := func(context.Context, ops.Session) error {
		t.Fatal("unexpected session")
		return nil
	}
	open, cancel := context.WithCancel(t.Context())
	cancel()
	if err, _ := port.Open(open, d, run); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled read: %v", err)
	}
	if err, _ := port.Open(t.Context(), d, run); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing credentials: %v", err)
	}
	if err := os.WriteFile(profile.EnvFile, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err, closeErr := port.Open(t.Context(), d, run); failure.Primary(err) != failure.CodeUnsupported || closeErr != nil {
		t.Fatalf("retry did not reach platform lookup: %v, %v", err, closeErr)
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
			dialer, err := bootstrap.FromEnvironment(ctx, env, profile)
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

func TestEnvironmentPortInstallsObserversAndPolicies(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	profile := nboot.Environment{EnvFile: filepath.Join(dir, "credentials")}
	if err := os.WriteFile(profile.EnvFile, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	env := nboot.Env{Home: dir, Environ: map[string]string{"EXPECT_RECORD": "off", "NC_DEVICE_USERNAME": "operator", "NC_DEVICE_PASSWORD": "fixture"}}
	blocked := errors.New("blocked before dial")
	policies := []connector.Policy{func(context.Context, connector.Check) error { return blocked }}
	var denials int
	opts := []bootstrap.EnvironmentOption{bootstrap.WithPolicies(policies...), bootstrap.WithObserver(func(_ context.Context, e connector.Event) {
		if e.Kind == connector.PolicyDenied && e.Op == connector.OpLogin && e.Phase == connector.CheckOperation {
			denials++
		}
	})}
	port := bootstrap.EnvironmentPort(env, profile, opts...)
	policies[0], opts[0] = nil, nil
	d := device.Device{ID: "demo", Platform: "cisco_ios", Mgmt: netip.MustParseAddr("192.0.2.1")}
	err, closeErr := port.Open(t.Context(), d, func(context.Context, ops.Session) error {
		t.Fatal("session unexpectedly opened")
		return nil
	})
	if !errors.Is(err, blocked) || closeErr != nil || denials != 1 {
		t.Fatal(err, closeErr, denials)
	}
}
