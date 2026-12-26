package bootstrap_test

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	gssh "github.com/gliderlabs/ssh"

	"github.com/gatework/net-connector/bootstrap"
	"github.com/gatework/net-connector/connector"
	"github.com/gatework/net-connector/terminal"
	nboot "github.com/gatework/netops/bootstrap"
	"github.com/gatework/netops/device"
	"github.com/gatework/netops/failure"
	"github.com/gatework/netops/ops"
)

func TestDialerRetriesWithCurrentContext(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	profile := nboot.Environment{EnvFile: filepath.Join(dir, "credentials")}
	env := nboot.Env{Home: dir, Environ: map[string]string{
		"NC_DEVICE_USERNAME": "operator", "NC_DEVICE_PASSWORD": "fixture",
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

type recording struct {
	label          string
	received, sent strings.Builder
	closes         int
}

func (r *recording) Received(p []byte) error {
	r.received.Write(p)
	return nil
}

func (r *recording) Sent(p []byte) error {
	r.sent.Write(p)
	return nil
}

func (r *recording) Close() error {
	r.closes++
	return nil
}

func (r *recording) open(label string) (terminal.Recording, error) {
	r.label = label
	return r, nil
}

func TestFromEnvironmentExplicitRecorder(t *testing.T) {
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
		name          string
		inject, reset bool
	}{
		{"default", false, false},
		{"injected", true, false},
		{"reset", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			home := t.TempDir()
			data := filepath.Join(home, "data")
			env := nboot.Env{Home: home, Environ: map[string]string{
				"GATEWORK_DATA_HOME": data, "EXPECT_RECORD": "on", "EXPECT_RECORD_FORMATS": "invalid",
				"NC_DEVICE_USERNAME": "operator", "NC_DEVICE_PASSWORD": "fixture",
			}}
			profile := nboot.Environment{Name: "lab", EnvFile: filepath.Join(home, "credentials"),
				SSH: nboot.SSHSettings{KnownHosts: filepath.Join(home, "known_hosts"), HostKeyPolicy: "accept-new", Port: int(addr.Port())}}
			if err := os.WriteFile(profile.EnvFile, []byte("EXPECT_RECORD_DIR=~/ignored\n"), 0600); err != nil {
				t.Fatal(err)
			}
			var rec recording
			var opts []bootstrap.EnvironmentOption
			if tc.inject {
				opts = append(opts, bootstrap.WithRecorder(rec.open))
			}
			if tc.reset {
				opts = append(opts, bootstrap.WithRecorder(nil))
			}
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			dialer, err := bootstrap.FromEnvironment(ctx, env, profile, opts...)
			if err != nil {
				t.Fatal(err)
			}
			d := device.Device{ID: "test", Mgmt: addr.Addr(), Platform: "h3c"}.Normalize()
			opErr, closeErr := dialer.Open(ctx, d, func(context.Context, *connector.Session) error { return nil })
			if opErr != nil || closeErr != nil {
				t.Fatal(opErr, closeErr)
			}
			for _, path := range []string{filepath.Join(data, "lab.sqlite"), filepath.Join(home, "ignored")} {
				if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("recording touched %s: %v", path, err)
				}
			}
			if tc.inject && !tc.reset {
				if rec.label != d.Label() || rec.closes != 1 || !strings.Contains(rec.received.String(), "<core-1>") || !strings.Contains(rec.sent.String(), "quit") {
					t.Fatal("missing or incomplete application recording")
				}
			} else if rec.closes != 0 || rec.label != "" {
				t.Fatal("unexpected recording")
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
	env := nboot.Env{Home: dir, Environ: map[string]string{"NC_DEVICE_USERNAME": "operator", "NC_DEVICE_PASSWORD": "fixture"}}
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
