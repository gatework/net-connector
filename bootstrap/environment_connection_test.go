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

func recordingPeer(t *testing.T, users chan<- string) netip.AddrPort {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	server := &gssh.Server{
		PasswordHandler: func(ctx gssh.Context, password string) bool {
			if users != nil {
				users <- ctx.User()
			}
			return password == "fixture"
		},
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
	return netip.MustParseAddrPort(ln.Addr().String())
}

func TestFromEnvironmentExplicitRecorder(t *testing.T) {
	t.Parallel()
	addr := recordingPeer(t, nil)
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

func pinnedEnvironment(t *testing.T, user string) context.Context {
	t.Helper()
	path := filepath.Join(t.TempDir(), "deployment.env")
	if err := os.WriteFile(path, []byte("NC_DEVICE_USERNAME="+user+"\nNC_DEVICE_PASSWORD=fixture\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, err := nboot.WithCredentialFile(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	return ctx
}

func TestEnvironmentPortPinsArePerInvocation(t *testing.T) {
	t.Parallel()
	env := nboot.Env{Home: t.TempDir(), Environ: map[string]string{"NC_DEVICE_USERNAME": "reader", "NC_DEVICE_PASSWORD": "fixture"}}
	read, write, incomplete := t.Context(), pinnedEnvironment(t, "writer"), pinnedEnvironment(t, "")
	dev := device.Device{Platform: "h3c"}
	for _, first := range []context.Context{read, incomplete, write} {
		port := bootstrap.EnvironmentPort(env, nboot.Environment{})
		_ = port.CanConnect(first, dev)
		if !port.CanConnect(read, dev) || port.CanConnect(incomplete, dev) || !port.CanConnect(write, dev) {
			t.Fatal("credential availability crossed invocation boundaries")
		}
	}
}

func TestEnvironmentPortSeparatesCredentialsAndRecording(t *testing.T) {
	t.Parallel()
	users := make(chan string, 8)
	addr := recordingPeer(t, users)
	home := t.TempDir()
	var rec recording
	env := nboot.Env{Home: home, Environ: map[string]string{
		"NC_DEVICE_USERNAME": "reader", "NC_DEVICE_PASSWORD": "fixture",
	}}
	profile := nboot.Environment{SSH: nboot.SSHSettings{KnownHosts: filepath.Join(home, "known_hosts"), HostKeyPolicy: "accept-new", Port: int(addr.Port())}}
	port := bootstrap.EnvironmentPort(env, profile, bootstrap.WithRecorder(rec.open))
	dev := device.Device{ID: "test", Mgmt: addr.Addr(), Platform: "h3c"}.Normalize()
	for _, user := range []string{"reader", "a", "b", "reader"} {
		ctx := t.Context()
		if user != "reader" {
			ctx = pinnedEnvironment(t, user)
		}
		bounded, cancel := context.WithTimeout(ctx, 10*time.Second)
		opErr, closeErr := port.Open(bounded, dev, func(context.Context, ops.Session) error { return nil })
		cancel()
		if opErr != nil || closeErr != nil {
			t.Fatal(opErr, closeErr)
		}
		if got := <-users; got != user {
			t.Errorf("session selected the wrong identity for %s", user)
		}
	}
	if rec.closes != 2 {
		t.Fatalf("want only two ordinary session recordings, got %d", rec.closes)
	}
}

func TestEnvironmentPortConcurrentPins(t *testing.T) {
	t.Parallel()
	env := nboot.Env{Home: t.TempDir(), Environ: map[string]string{"NC_DEVICE_USERNAME": "reader", "NC_DEVICE_PASSWORD": "fixture"}}
	port := bootstrap.EnvironmentPort(env, nboot.Environment{})
	dev := device.Device{Platform: "h3c"}
	for _, tc := range []struct {
		name string
		ctx  context.Context
		want bool
	}{
		{"profile", t.Context(), true},
		{"writer", pinnedEnvironment(t, "writer"), true},
		{"incomplete", pinnedEnvironment(t, ""), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			for range 4 {
				if port.CanConnect(tc.ctx, dev) != tc.want {
					t.Fatal("credential availability changed across requests")
				}
			}
		})
	}
}

func TestFromEnvironmentPinnedIdentityGuard(t *testing.T) {
	t.Parallel()
	addr := recordingPeer(t, nil)
	dir := t.TempDir()
	env := nboot.Env{Home: dir}
	profile := nboot.Environment{
		EnvFile: filepath.Join(dir, "missing"),
		SSH:     nboot.SSHSettings{KnownHosts: filepath.Join(dir, "known_hosts"), HostKeyPolicy: "accept-new", Port: int(addr.Port())},
	}
	ctx, cancel := context.WithTimeout(pinnedEnvironment(t, "deployer"), 10*time.Second)
	defer cancel()
	var rec recording
	d, err := bootstrap.FromEnvironment(ctx, env, profile, bootstrap.WithIdentity(connector.IdentityEnforce), bootstrap.WithRecorder(rec.open))
	if err != nil {
		t.Fatal(err)
	}
	dev := device.Device{ID: "test", Name: "other", Mgmt: addr.Addr(), Platform: "h3c"}.Normalize()
	opErr, closeErr := d.Open(ctx, dev, func(ctx context.Context, s *connector.Session) error {
		return s.Save(ctx)
	})
	if failure.Primary(opErr) != failure.CodeDrifted || failure.Reason(opErr) != "identity_mismatch" || closeErr != nil {
		t.Fatalf("save=%v, close=%v", opErr, closeErr)
	}
	if rec.closes != 0 || rec.label != "" {
		t.Fatal("recorded a deployment session")
	}
}
