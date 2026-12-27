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
	nboot "github.com/gatework/netops/v2/bootstrap"
	"github.com/gatework/netops/v2/device"
	"github.com/gatework/netops/v2/failure"
	"github.com/gatework/netops/v2/ops"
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
		name   string
		inject bool
		reset  bootstrap.EnvironmentOption
	}{
		{"default", false, nil},
		{"injected", true, nil},
		{"reset", true, bootstrap.WithRecorder(nil)},
		{"nil provider", true, bootstrap.WithRecorderProvider[*recording](nil)},
		{"nil opener", true, bootstrap.WithRecorderProvider(func(map[string]string) (func(string) (*recording, error), error) {
			return nil, nil
		})},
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
			if tc.reset != nil {
				opts = append(opts, tc.reset)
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
			if tc.inject && tc.reset == nil {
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
		_ = port.CheckCredentials(first, dev)
		if port.CheckCredentials(read, dev) != nil || failure.Primary(port.CheckCredentials(incomplete, dev)) != failure.CodeNoCreds || port.CheckCredentials(write, dev) != nil {
			t.Fatal("credential availability crossed invocation boundaries")
		}
	}
}

func TestEnvironmentPortSeparatesCredentialsAndRecording(t *testing.T) {
	t.Parallel()
	users := make(chan string, 8)
	addr := recordingPeer(t, users)
	home := t.TempDir()
	var recordings []*recording
	env := nboot.Env{Home: home, Environ: map[string]string{
		"NC_DEVICE_USERNAME": "reader", "NC_DEVICE_PASSWORD": "fixture",
	}}
	profile := nboot.Environment{SSH: nboot.SSHSettings{KnownHosts: filepath.Join(home, "known_hosts"), HostKeyPolicy: "accept-new", Port: int(addr.Port())}}
	var calls int
	provider := bootstrap.WithRecorderProvider(func(settings map[string]string) (func(string) (*recording, error), error) {
		calls++
		if settings["NC_DEVICE_USERNAME"] != "" || settings["NC_DEVICE_PASSWORD"] != "" {
			t.Fatal("deployment credentials reached the recorder provider")
		}
		delete(settings, "NC_DEVICE_PASSWORD")
		return func(label string) (*recording, error) {
			rec := &recording{label: label}
			recordings = append(recordings, rec)
			return rec, nil
		}, nil
	})
	port := bootstrap.EnvironmentPort(env, profile, provider)
	dev := device.Device{ID: "test", Mgmt: addr.Addr(), Platform: "h3c"}.Normalize()
	for _, user := range []string{"a", "reader", "b", "reader"} {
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
	if calls != 1 || len(recordings) != 2 {
		t.Fatalf("want one provider setup and two ordinary recordings, got %d and %d", calls, len(recordings))
	}
	for _, rec := range recordings {
		if rec.closes != 1 || rec.label != dev.Label() {
			t.Fatal("each ordinary session must own and close its recording")
		}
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
				if (port.CheckCredentials(tc.ctx, dev) == nil) != tc.want {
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
	d, err := bootstrap.FromEnvironment(ctx, env, profile, bootstrap.WithRecorder(rec.open))
	if err != nil {
		t.Fatal(err)
	}
	dev := device.Device{ID: "test", Name: "other", Mgmt: addr.Addr(), Platform: "h3c"}.Normalize()
	opErr, closeErr := d.Open(ctx, dev, func(ctx context.Context, s *connector.Session) error {
		_, saveErr := s.Save(ctx)
		return saveErr
	})
	if failure.Primary(opErr) != failure.CodeDrifted || failure.Reason(opErr) != "identity_mismatch" || closeErr != nil {
		t.Fatalf("save=%v, close=%v", opErr, closeErr)
	}
	if rec.closes != 0 || rec.label != "" {
		t.Fatal("recorded a deployment session")
	}
}

func TestRecorderProviderSeesMergedSettingsLazily(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	profile := nboot.Environment{EnvFile: filepath.Join(home, "app.env")}
	if err := os.WriteFile(profile.EnvFile, []byte("EXPECT_RECORD_FORMATS=file\nEXPECT_RECORD_MAX_SIZE=extra\nNC_DEVICE_PASSWORD=fake\nEXPECT_RECORD_SECRET=fake\nOTHER=fake\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	env := nboot.Env{Home: home, Environ: map[string]string{"EXPECT_RECORD_FORMATS": "process"}}
	calls := 0
	bad := errors.New("private recording settings")
	opt := bootstrap.WithRecorderProvider(func(settings map[string]string) (func(string) (*recording, error), error) {
		calls++
		if settings["NC_DEVICE_PASSWORD"] != "" || settings["EXPECT_RECORD_SECRET"] != "" || settings["OTHER"] != "" || settings["EXPECT_RECORD_FORMATS"] != "process" || settings["EXPECT_RECORD_MAX_SIZE"] != "extra" {
			t.Fatal("lost effective application settings")
		}
		settings["EXPECT_RECORD_FORMATS"] = "mutated"
		return nil, bad
	})
	port := bootstrap.EnvironmentPort(env, profile, opt)
	if calls != 0 {
		t.Fatal("recorder provider evaluated before connection")
	}
	if err, _ := port.Open(t.Context(), device.Device{}, func(context.Context, ops.Session) error { return nil }); !errors.Is(err, bad) ||
		failure.Primary(err) != failure.CodeInvalid || strings.Contains(err.Error(), "private") {
		t.Fatalf("provider error: %v", err)
	}
	if calls != 1 || env.Environ["EXPECT_RECORD_FORMATS"] != "process" {
		t.Fatal("recorder changed caller settings")
	}
	if _, err := bootstrap.FromEnvironment(pinnedEnvironment(t, "writer"), env, profile, opt); err != nil || calls != 1 {
		t.Fatalf("pinned dialer called the recorder provider: %v", err)
	}
	if _, err := bootstrap.FromEnvironment(t.Context(), env, profile, opt, bootstrap.WithRecorder(nil)); err != nil || calls != 1 {
		t.Fatalf("recorder override failed: %v", err)
	}
}

func TestCredentialSettingsUseSelectedDocument(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	file := filepath.Join(dir, ".env")
	if err := os.WriteFile(file, []byte("EXPECT_RECORD_FORMATS=jsonl\n"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, file, want string
		disabled         bool
	}{
		{"selected", "", "jsonl", false},
		{"disabled", "", "", true},
		{"explicit", file, "jsonl", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			called := 0
			record := bootstrap.WithRecorderProvider(func(settings map[string]string) (func(string) (*recording, error), error) {
				called++
				if settings["EXPECT_RECORD_FORMATS"] != tc.want {
					t.Error("wrong recording settings")
				}
				return nil, nil
			})
			env := nboot.Env{Home: t.TempDir(), App: "example", Environ: map[string]string{"NC_DEVICE_USERNAME": "test", "NC_DEVICE_PASSWORD": "test"}}
			port := bootstrap.EnvironmentPort(env, nboot.Environment{EnvFile: tc.file}, bootstrap.WithCredentialSettings(filepath.Join(dir, "tool.yml"), tc.disabled), record)
			if called != 0 {
				t.Fatal("eager loading")
			}
			for range 2 {
				if err, _ := port.Open(t.Context(), device.Device{Platform: "unknown"}, func(context.Context, ops.Session) error { t.Fatal("unexpected session"); return nil }); failure.Primary(err) != failure.CodeUnsupported {
					t.Fatalf("setup failed: %v", err)
				}
			}
			if called != 1 {
				t.Fatalf("recording provider called %d times", called)
			}
		})
	}
}
