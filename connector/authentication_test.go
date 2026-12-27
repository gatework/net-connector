package connector_test

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/pem"
	"io"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"testing"
	"time"

	gssh "github.com/gliderlabs/ssh"
	xssh "golang.org/x/crypto/ssh"

	"github.com/gatework/net-connector/connector"
	"github.com/gatework/net-connector/terminal"
	"github.com/gatework/net-connector/transport"
	"github.com/gatework/net-connector/transport/ssh"
	"github.com/gatework/netops/v2/credential"
	"github.com/gatework/netops/v2/failure"
	"github.com/gatework/netops/v2/secret"
)

const loginPassword = "loopback-login-fixture"

// The wire and the trace provide independent evidence: SSH authentication
// with the target password spends the single login attempt before the CLI.
func TestDialer_DialSSHAndCLIPassword(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name      string
		method    transport.AuthMethod
		repeat    bool
		wantInput string
		wantLogin bool
	}{
		{name: "SSH password", method: transport.AuthPassword},
		{name: "SSH keyboard interactive", method: transport.AuthKeyboardInteractive},
		{name: "SSH key and CLI password", method: transport.AuthPublicKey, wantInput: loginPassword + "\nscreen-length disable\nquit\n", wantLogin: true},
		{name: "SSH key and repeated CLI prompt", method: transport.AuthPublicKey, repeat: true, wantInput: loginPassword + "\n"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			matched := make(chan bool, 1)
			addr, creds := startLoginServer(t, tt.method, func(s gssh.Session) {
				matched <- runLoginShell(s, tt.repeat) == tt.wantInput
			})
			tr, err := ssh.New(ssh.Options{HostKeys: ssh.AcceptNew, KnownHosts: filepath.Join(t.TempDir(), "known_hosts")})
			if err != nil {
				t.Fatal(err)
			}
			var log events
			opts := options(t, transport.Retrying{Dialer: tr, Retries: 1})
			opts.Port, opts.Credentials, opts.Observe = int(addr.Port()), creds, log.Observe
			d, err := connector.NewDialer(opts)
			if err != nil {
				t.Fatal(err)
			}
			dv := dev("h3c")
			dv.Mgmt = addr.Addr()
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			s, err := d.Dial(ctx, dv)
			if s != nil {
				if closeErr := s.Close(); closeErr != nil {
					t.Error(closeErr)
				}
			}
			if tt.wantLogin {
				if s == nil || err != nil {
					t.Fatalf("key login with a single CLI password failed: %v", err)
				}
			} else if s != nil || code(err) != failure.CodeAuth || failure.Reason(err) != string(terminal.ReasonLoginFailed) {
				t.Fatalf("second password request = %v", err)
			}
			select {
			case ok := <-matched:
				if !ok {
					t.Error("unexpected CLI bytes after SSH authentication")
				}
			case <-ctx.Done():
				t.Fatal("SSH shell did not stop")
			}
			checkLoginTrace(t, &log, tt.method, tt.repeat)
		})
	}
}

// Read rejected logins through EOF so even a partial extra write is visible.
// The raw bytes are compared only in memory and never printed.
func runLoginShell(s gssh.Session, repeat bool) string {
	var input bytes.Buffer
	lines := bufio.NewScanner(io.TeeReader(s, &input))
	_, _ = io.WriteString(s, "\r\nPassword: ")
	for lines.Scan() {
		switch lines.Text() {
		case loginPassword:
			if repeat {
				_, _ = io.WriteString(s, "\r\nPassword: ")
			} else {
				_, _ = io.WriteString(s, "\r\n<core-1>")
			}
		case "screen-length disable":
			_, _ = io.WriteString(s, "screen-length disable\r\n<core-1>")
		default:
			return input.String()
		}
	}
	return input.String()
}

func startLoginServer(t *testing.T, method transport.AuthMethod, shell gssh.Handler) (netip.AddrPort, credential.Static) {
	t.Helper()
	_, hostKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := xssh.NewSignerFromKey(hostKey)
	if err != nil {
		t.Fatal(err)
	}
	creds := credential.Static{Username: "admin", Password: secret.New(loginPassword)}
	srv := &gssh.Server{HostSigners: []gssh.Signer{signer}, Handler: shell}
	switch method {
	case transport.AuthPassword:
		srv.PasswordHandler = func(_ gssh.Context, pw string) bool { return pw == loginPassword }
	case transport.AuthKeyboardInteractive:
		srv.KeyboardInteractiveHandler = func(_ gssh.Context, challenge xssh.KeyboardInteractiveChallenge) bool {
			answers, err := challenge("", "", []string{"Password: "}, []bool{false})
			return err == nil && len(answers) == 1 && answers[0] == loginPassword
		}
	case transport.AuthPublicKey:
		public, private, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		key, err := xssh.NewPublicKey(public)
		if err != nil {
			t.Fatal(err)
		}
		block, err := xssh.MarshalPrivateKey(private, "")
		if err != nil {
			t.Fatal(err)
		}
		creds.IdentityFile = filepath.Join(t.TempDir(), "identity")
		if err := os.WriteFile(creds.IdentityFile, pem.EncodeToMemory(block), 0o600); err != nil {
			t.Fatal(err)
		}
		srv.PublicKeyHandler = func(_ gssh.Context, offered gssh.PublicKey) bool { return gssh.KeysEqual(key, offered) }
	case transport.AuthUnset:
		t.Fatal("missing SSH authentication method")
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		_ = srv.Serve(ln)
	}()
	t.Cleanup(func() {
		_ = srv.Close()
		_ = ln.Close()
		<-stopped
	})
	return netip.MustParseAddrPort(ln.Addr().String()), creds
}

func checkLoginTrace(t *testing.T, log *events, method transport.AuthMethod, repeat bool) {
	t.Helper()
	log.mu.Lock()
	defer log.mu.Unlock()
	var attempts, auth, prompts int
	for _, ev := range log.got {
		if ev.Kind == connector.TransportEvent {
			if ev.Transport.Kind == transport.EventAttempt {
				attempts++
			}
			if ev.Transport.Kind == transport.EventAuthentication {
				auth++
				if ev.Op != connector.OpLogin || ev.Transport.Method != method || ev.Transport.Peer != transport.PeerTarget {
					t.Error("unexpected SSH authentication event")
				}
			}
		}
		if ev.Kind == connector.TerminalEvent && ev.Terminal.Kind == terminal.PasswordPrompt {
			prompts++
			if auth != 1 || ev.Op != connector.OpLogin || !ev.Terminal.Sensitive || ev.Terminal.Bytes != 0 || ev.Terminal.Written != 0 {
				t.Error("unexpected password prompt event")
			}
		}
	}
	want := 1
	if repeat {
		want++
	}
	if attempts != 1 || auth != 1 || prompts != want {
		t.Errorf("attempts = %d, SSH credentials = %d, CLI prompts = %d, want 1, 1, %d", attempts, auth, prompts, want)
	}
}
