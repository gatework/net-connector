package ssh_test

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/pem"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	gssh "github.com/gliderlabs/ssh"
	xssh "golang.org/x/crypto/ssh"

	"github.com/gatework/net-connector/transport"
	"github.com/gatework/net-connector/transport/ssh"
	"github.com/gatework/netops/v2/failure"
)

func TestConnectedObserverExitClosesRoot(t *testing.T) {
	t.Parallel()
	for _, shell := range []bool{false, true} {
		t.Run(map[bool]string{false: "connect", true: "dial"}[shell], func(t *testing.T) {
			t.Parallel()
			peer := make(chan context.Context, 1)
			dev := start(t, signer(t), func(srv *gssh.Server) {
				srv.PasswordHandler = func(ctx gssh.Context, _ string) bool {
					peer <- ctx
					return true
				}
			})
			d, err := ssh.New(ssh.Options{KnownHosts: filepath.Join(t.TempDir(), "known_hosts"), HostKeys: ssh.AcceptNew})
			if err != nil {
				t.Fatal(err)
			}
			ctx := transport.WithTrace(t.Context(), func(_ context.Context, e transport.Event) {
				if e.Kind == transport.EventConnected {
					runtime.Goexit()
				}
			})
			done := make(chan struct{})
			go func() {
				defer close(done)
				if shell {
					conn, dialErr := d.Dial(ctx, target(dev.addr), auth, transport.Window{})
					if conn.Stream != nil {
						_ = conn.Stream.Close()
					}
					t.Errorf("unexpected Dial return: %v", dialErr)
					return
				}
				_, root, dialErr := d.Connect(ctx, target(dev.addr), auth)
				if root != nil {
					_ = root.Close()
				}
				t.Errorf("unexpected Connect return: %v", dialErr)
			}()
			<-done
			select {
			case remote := <-peer:
				select {
				case <-remote.Done():
				case <-time.After(3 * time.Second):
					t.Fatal("SSH transport remained open")
				}
			default:
				t.Fatal("client did not authenticate")
			}
		})
	}
}

func TestDialer_DialPasswordUseAndTrace(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name   string
		jump   bool
		method transport.AuthMethod
	}{
		{name: "password", method: transport.AuthPassword},
		{name: "keyboard interactive", method: transport.AuthKeyboardInteractive},
		{name: "key only", method: transport.AuthPublicKey},
		{name: "jump password and target key", jump: true, method: transport.AuthPublicKey},
		{name: "jump and target passwords", jump: true, method: transport.AuthPassword},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var events []transport.Event
			ctx := transport.WithTrace(t.Context(), func(_ context.Context, event transport.Event) {
				events = append(events, event)
			})
			opts := ssh.Options{KnownHosts: filepath.Join(t.TempDir(), "known_hosts"), HostKeys: ssh.AcceptNew}
			want := []transport.Event{{Kind: transport.EventAttempt, Attempt: 1, Protocol: transport.ProtocolSSH}}
			if tt.jump {
				credentials := auth
				opts.Jump = start(t, signer(t)).addr
				opts.JumpAuth = &credentials
				want = append(want, transport.Event{
					Kind: transport.EventAuthentication, Attempt: 1, Protocol: transport.ProtocolSSH,
					Peer: transport.PeerJump, Method: transport.AuthPassword,
				})
			}
			targetAuth := auth
			dev := start(t, signer(t), func(srv *gssh.Server) {
				switch tt.method {
				case transport.AuthPublicKey:
					targetAuth.IdentityFile = writeIdentity(t)
					srv.PublicKeyHandler = func(gssh.Context, gssh.PublicKey) bool { return true }
				case transport.AuthKeyboardInteractive:
					srv.PasswordHandler = nil
					srv.KeyboardInteractiveHandler = func(_ gssh.Context, challenge xssh.KeyboardInteractiveChallenge) bool {
						if _, err := challenge("", "private banner", nil, nil); err != nil {
							return false
						}
						answer, err := challenge("", "", []string{"private prompt"}, []bool{false})
						return err == nil && len(answer) == 1 && answer[0] == auth.Password.Reveal()
					}
				case transport.AuthPassword:
					// The default server already requires a password.
				case transport.AuthUnset:
					t.Fatal("missing test method")
				}
			})
			d, err := ssh.New(opts)
			if err != nil {
				t.Fatal(err)
			}
			conn, err := d.Dial(ctx, target(dev.addr), targetAuth, transport.Window{})
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Stream.Close()
			if conn.PasswordUsed != (tt.method != transport.AuthPublicKey) {
				t.Errorf("incorrect destination password flag: %t", conn.PasswordUsed)
			}
			want = append(want, transport.Event{
				Kind: transport.EventAuthentication, Attempt: 1, Protocol: transport.ProtocolSSH, Peer: transport.PeerTarget, Method: tt.method,
			}, transport.Event{Kind: transport.EventConnected, Attempt: 1, Protocol: transport.ProtocolSSH})
			if !slices.Equal(events, want) {
				t.Fatalf("trace %+v, want %+v", events, want)
			}
		})
	}
}

// writeIdentity creates an ephemeral key strictly for the loopback server.
func writeIdentity(t *testing.T) string {
	t.Helper()
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	block, err := xssh.MarshalPrivateKey(key, "")
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "identity")
	if err := os.WriteFile(path, pem.EncodeToMemory(block), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestDialer_JumpAuthenticationStopsRouting(t *testing.T) {
	t.Parallel()
	jump := start(t, signer(t), func(srv *gssh.Server) {
		srv.LocalPortForwardingCallback = func(gssh.Context, string, uint32) bool { return false }
	})
	d, err := ssh.New(ssh.Options{KnownHosts: filepath.Join(t.TempDir(), "kh"), HostKeys: ssh.AcceptNew, Jump: jump.addr})
	if err != nil {
		t.Fatal(err)
	}
	var events []transport.Event
	ctx := transport.WithTrace(t.Context(), func(_ context.Context, event transport.Event) { events = append(events, event) })
	var secondary atomic.Int32
	route := transport.Fallback{Primary: d, Secondary: counting{d, &secondary}}
	retry := transport.Retrying{Dialer: route, Retries: 2, Backoff: time.Nanosecond}
	_, err = retry.Dial(ctx, target(jump.addr), auth, transport.Window{})
	if failure.Primary(err) != failure.CodeUnreachable || transport.Retryable(err) || jump.logins.Load() != 1 || secondary.Load() != 0 {
		t.Fatalf("jump logins=%d, secondary dials=%d, err=%v", jump.logins.Load(), secondary.Load(), err)
	}
	want := []transport.Event{
		{Kind: transport.EventAttempt, Protocol: transport.ProtocolSSH, Attempt: 1},
		{Kind: transport.EventAuthentication, Protocol: transport.ProtocolSSH, Attempt: 1, Peer: transport.PeerJump, Method: transport.AuthPassword},
		{Kind: transport.EventFailed, Protocol: transport.ProtocolSSH, Attempt: 1, Code: failure.CodeUnreachable},
	}
	if !slices.Equal(events, want) {
		t.Fatalf("trace %+v, want %+v", events, want)
	}
}

func TestDialer_HostKeyRefusalEndsAttemptBeforeAuthentication(t *testing.T) {
	t.Parallel()
	dev := start(t, signer(t))
	d, err := ssh.New(ssh.Options{KnownHosts: filepath.Join(t.TempDir(), "kh")})
	if err != nil {
		t.Fatal(err)
	}
	var events []transport.Event
	ctx := transport.WithTrace(t.Context(), func(_ context.Context, event transport.Event) { events = append(events, event) })
	_, err = d.Dial(ctx, target(dev.addr), auth, transport.Window{})
	want := []transport.Event{
		{Kind: transport.EventAttempt, Protocol: transport.ProtocolSSH, Attempt: 1},
		{Kind: transport.EventFailed, Protocol: transport.ProtocolSSH, Attempt: 1, Code: failure.CodeHostKey, Reason: "unknown_host_key"},
	}
	if dev.logins.Load() != 0 || failure.Primary(err) != failure.CodeHostKey || !slices.Equal(events, want) {
		t.Fatalf("trace=%+v, logins=%d, err=%v", events, dev.logins.Load(), err)
	}
}

// A trusted jump host may accept the initial SSH "none" request. A
// subsequent refusal to forward is still a post-login failure.
func TestDialer_AuthenticatedJumpWithoutPasswordStopsRetries(t *testing.T) {
	t.Parallel()
	jump := start(t, signer(t), func(srv *gssh.Server) {
		srv.PasswordHandler = nil
		srv.LocalPortForwardingCallback = func(gssh.Context, string, uint32) bool { return false }
	})
	d, err := ssh.New(ssh.Options{KnownHosts: filepath.Join(t.TempDir(), "kh"), HostKeys: ssh.AcceptNew, Jump: jump.addr})
	if err != nil {
		t.Fatal(err)
	}
	var calls atomic.Int32
	retry := transport.Retrying{Dialer: counting{d, &calls}, Retries: 1, Backoff: time.Nanosecond}
	_, err = retry.Dial(t.Context(), target(jump.addr), auth, transport.Window{})
	if failure.Primary(err) != failure.CodeUnreachable || transport.Retryable(err) || calls.Load() != 1 {
		t.Fatalf("dials=%d, err=%v", calls.Load(), err)
	}
}

func TestDialer_AuthenticationCancellation(t *testing.T) {
	t.Parallel()
	dev := start(t, signer(t))
	d, err := ssh.New(ssh.Options{KnownHosts: filepath.Join(t.TempDir(), "kh"), HostKeys: ssh.AcceptNew})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var events []transport.Event
	ctx = transport.WithTrace(ctx, func(_ context.Context, ev transport.Event) {
		events = append(events, ev)
		if ev.Kind == transport.EventAuthentication {
			cancel()
		}
	})
	retry := transport.Retrying{Dialer: d, Retries: 2, Backoff: time.Nanosecond}
	_, err = retry.Dial(ctx, target(dev.addr), auth, transport.Window{})
	want := []transport.Event{
		{Kind: transport.EventAttempt, Protocol: transport.ProtocolSSH, Attempt: 1},
		{Kind: transport.EventAuthentication, Protocol: transport.ProtocolSSH, Attempt: 1, Peer: transport.PeerTarget, Method: transport.AuthPassword},
		{Kind: transport.EventFailed, Protocol: transport.ProtocolSSH, Attempt: 1, Code: failure.CodeCancelled},
	}
	if dev.logins.Load() != 0 || failure.Primary(err) != failure.CodeCancelled || !slices.Equal(events, want) {
		t.Fatalf("trace=%+v, logins=%d, err=%v", events, dev.logins.Load(), err)
	}
}
