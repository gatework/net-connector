package ssh_test

import (
	"context"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	gssh "github.com/gliderlabs/ssh"
	"github.com/skeema/knownhosts"
	"go.uber.org/goleak"
	xssh "golang.org/x/crypto/ssh"

	"github.com/gatework/net-connector/transport"
	"github.com/gatework/net-connector/transport/ssh"
	"github.com/gatework/netops/v2/failure"
	"github.com/gatework/netops/v2/secret"
)

func TestMain(m *testing.M) { goleak.VerifyTestMain(m) }

// server is an in-process SSH device: password "s3cret", a PTY shell that
// prints a prompt and echoes lines back.
type server struct {
	addr    string
	logins  atomic.Int32
	forward atomic.Int32
}

func signer(t *testing.T) gssh.Signer {
	t.Helper()
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	s, err := xssh.NewSignerFromKey(key)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func start(t *testing.T, key gssh.Signer, configure ...func(*gssh.Server)) *server {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	s := &server{addr: ln.Addr().String()}
	srv := &gssh.Server{
		HostSigners: []gssh.Signer{key},
		PasswordHandler: func(_ gssh.Context, pw string) bool {
			s.logins.Add(1)
			return pw == "s3cret"
		},
		LocalPortForwardingCallback: func(gssh.Context, string, uint32) bool { s.forward.Add(1); return true },
		ChannelHandlers: map[string]gssh.ChannelHandler{
			"session":      gssh.DefaultSessionHandler,
			"direct-tcpip": gssh.DirectTCPIPHandler,
		},
		Handler: func(sess gssh.Session) {
			pty, _, ok := sess.Pty()
			if !ok || pty.Window.Width < 80 {
				_, _ = io.WriteString(sess, "no pty\n")
				return
			}
			_, _ = io.WriteString(sess, "sw1#")
			buf := make([]byte, 256)
			for {
				n, err := sess.Read(buf)
				if err != nil {
					return
				}
				if strings.Contains(string(buf[:n]), "exit") {
					return
				}
				_, _ = sess.Write(buf[:n])
				_, _ = io.WriteString(sess, "sw1#")
			}
		},
	}
	for _, apply := range configure {
		apply(srv)
	}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	return s
}

func target(addr string) transport.Target {
	host, port, _ := net.SplitHostPort(addr)
	var p int
	for _, c := range port {
		p = p*10 + int(c-'0')
	}
	return transport.Target{Host: host, Port: p}
}

var auth = transport.Auth{Username: "admin", Password: secret.New("s3cret")}

func dial(t *testing.T, o ssh.Options, addr string, a transport.Auth) (io.ReadWriteCloser, error) {
	t.Helper()
	d, err := ssh.New(o)
	if err != nil {
		t.Fatal(err)
	}
	conn, err := d.Dial(t.Context(), target(addr), a, transport.Window{Width: 511, Height: 24})
	return conn.Stream, err
}

func readUntil(t *testing.T, r io.Reader, want string) {
	t.Helper()
	var got []byte
	buf := make([]byte, 64)
	deadline := time.Now().Add(5 * time.Second)
	for !strings.Contains(string(got), want) {
		if time.Now().After(deadline) {
			t.Fatalf("read %q, want %q", got, want)
		}
		n, err := r.Read(buf)
		if err != nil {
			t.Fatalf("read %q then %v", got, err)
		}
		got = append(got, buf[:n]...)
	}
}

func TestHostKeyPolicies(t *testing.T) {
	t.Parallel()
	key := signer(t)
	srv := start(t, key)
	kh := filepath.Join(t.TempDir(), "known_hosts")

	if _, err := dial(t, ssh.Options{KnownHosts: kh}, srv.addr, auth); failure.Primary(err) != failure.CodeHostKey {
		t.Fatalf("strict unknown: %v", err)
	}
	s, err := dial(t, ssh.Options{KnownHosts: kh, HostKeys: ssh.AcceptNew}, srv.addr, auth)
	if err != nil {
		t.Fatalf("accept-new: %v", err)
	}
	readUntil(t, s, "sw1#")
	if _, err := io.WriteString(s, "show clock\n"); err != nil {
		t.Fatal(err)
	}
	readUntil(t, s, "show clock")
	_ = s.Close()

	s, err = dial(t, ssh.Options{KnownHosts: kh}, srv.addr, auth)
	if err != nil {
		t.Fatalf("strict after recording: %v", err)
	}
	_ = s.Close()

	// The device is re-keyed on the same address.
	rekeyed := start(t, signer(t))
	body, _ := os.ReadFile(kh)
	_ = os.WriteFile(kh, []byte(strings.ReplaceAll(string(body), srv.addr[strings.LastIndex(srv.addr, ":")+1:], rekeyed.addr[strings.LastIndex(rekeyed.addr, ":")+1:])), 0o600)
	if _, err := dial(t, ssh.Options{KnownHosts: kh, HostKeys: ssh.AcceptNew}, rekeyed.addr, auth); failure.Primary(err) != failure.CodeHostKey || failure.Reason(err) != "changed_host_key" {
		t.Fatalf("accept-new changed: %v", err)
	}
	s, err = dial(t, ssh.Options{KnownHosts: kh, HostKeys: ssh.Replace}, rekeyed.addr, auth)
	if err != nil {
		t.Fatalf("replace: %v", err)
	}
	_ = s.Close()
	if s, err = dial(t, ssh.Options{KnownHosts: kh}, rekeyed.addr, auth); err != nil {
		t.Fatalf("strict after replace: %v", err)
	}
	_ = s.Close()
}

func TestReplaceNeedsExplicitFile(t *testing.T) {
	t.Parallel()
	if _, err := ssh.New(ssh.Options{HostKeys: ssh.Replace}); failure.Primary(err) != failure.CodeInvalid {
		t.Fatalf("err = %v", err)
	}
}

func TestWrongPasswordIsAuthAndNotRetried(t *testing.T) {
	t.Parallel()
	var interactive atomic.Int32
	srv := start(t, signer(t), func(s *gssh.Server) {
		s.KeyboardInteractiveHandler = func(_ gssh.Context, challenge xssh.KeyboardInteractiveChallenge) bool {
			answers, _ := challenge("", "", []string{"Password:"}, []bool{false})
			interactive.Add(int32(len(answers)))
			return false
		}
	})
	kh := filepath.Join(t.TempDir(), "known_hosts")
	d, err := ssh.New(ssh.Options{KnownHosts: kh, HostKeys: ssh.AcceptNew})
	if err != nil {
		t.Fatal(err)
	}
	var calls atomic.Int32
	r := transport.Retrying{Dialer: counting{d, &calls}, Retries: 3, Backoff: time.Millisecond}
	_, err = r.Dial(t.Context(), target(srv.addr), transport.Auth{Username: "admin", Password: secret.New("wrong")}, transport.Window{})
	if failure.Primary(err) != failure.CodeAuth {
		t.Fatalf("err = %v", err)
	}
	if n := srv.logins.Load() + interactive.Load(); n != 1 || calls.Load() != 1 {
		t.Errorf("password submissions = %d, dials = %d; want one each", n, calls.Load())
	}
}

func TestKeyboardInteractive(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name   string
		rounds [][]bool
		want   int32
		ok     bool
	}{
		{"single hidden prompt", [][]bool{nil, {false}}, 1, true},
		{"repeated hidden prompt", [][]bool{{false}, {false}}, 1, false},
		{"several hidden fields", [][]bool{{false, false}}, 0, false},
		{"visible prompt", [][]bool{{true}}, 0, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var submitted atomic.Int32
			srv := start(t, signer(t), func(s *gssh.Server) {
				s.PasswordHandler = nil
				s.KeyboardInteractiveHandler = func(_ gssh.Context, challenge xssh.KeyboardInteractiveChallenge) bool {
					for _, echo := range tt.rounds {
						questions := make([]string, len(echo))
						for i := range questions {
							questions[i] = "Password:"
						}
						answers, err := challenge("", "", questions, echo)
						if err != nil {
							return false
						}
						submitted.Add(int32(len(answers)))
					}
					return true
				}
			})
			s, err := dial(t, ssh.Options{HostKeys: ssh.AcceptNew, KnownHosts: filepath.Join(t.TempDir(), "kh")}, srv.addr, auth)
			if s != nil {
				_ = s.Close()
			}
			if (err == nil) != tt.ok || !tt.ok && failure.Primary(err) != failure.CodeAuth || submitted.Load() != tt.want {
				t.Errorf("submissions = %d, error = %v", submitted.Load(), err)
			}
		})
	}
}

func TestTimeoutAfterCredentialStopsRetries(t *testing.T) {
	t.Parallel()
	release := make(chan struct{})
	defer close(release)
	var submissions atomic.Int32
	srv := start(t, signer(t), func(s *gssh.Server) {
		s.PasswordHandler = func(gssh.Context, string) bool {
			submissions.Add(1)
			<-release
			return false
		}
	})
	// The deadline also covers key exchange. Allow time for the loopback
	// handshake under -race so that the blocked password callback times out.
	d, err := ssh.New(ssh.Options{KnownHosts: filepath.Join(t.TempDir(), "kh"), HostKeys: ssh.AcceptNew, Timeout: 2 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	var calls atomic.Int32
	r := transport.Retrying{Dialer: counting{d, &calls}, Retries: 1, Backoff: time.Millisecond}
	_, err = r.Dial(t.Context(), target(srv.addr), auth, transport.Window{})
	if failure.Primary(err) != failure.CodeTimeout || transport.Retryable(err) || calls.Load() != 1 || submissions.Load() != 1 {
		t.Errorf("error = %v, retryable = %t, dials = %d, submissions = %d", err, transport.Retryable(err), calls.Load(), submissions.Load())
	}
}

func TestCancelWhileOpeningShell(t *testing.T) {
	t.Parallel()
	for _, jump := range []bool{false, true} {
		name := "direct"
		if jump {
			name = "jump"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			entered := make(chan struct{})
			release := make(chan struct{})
			defer close(release)
			srv := start(t, signer(t), func(s *gssh.Server) {
				s.PtyCallback = func(gssh.Context, gssh.Pty) bool {
					close(entered)
					<-release
					return true
				}
			})
			opts := ssh.Options{KnownHosts: filepath.Join(t.TempDir(), "kh"), HostKeys: ssh.AcceptNew}
			if jump {
				opts.Jump = start(t, signer(t)).addr
			}
			d, err := ssh.New(opts)
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			result := make(chan error, 1)
			go func() {
				conn, err := d.Dial(ctx, target(srv.addr), auth, transport.Window{})
				if conn.Stream != nil {
					_ = conn.Stream.Close()
				}
				result <- err
			}()
			select {
			case <-entered:
			case err := <-result:
				t.Fatalf("dial stopped before PTY request: %v", err)
			case <-time.After(4 * time.Second):
				t.Fatal("PTY request did not arrive")
			}
			cancel()
			select {
			case err := <-result:
				if failure.Primary(err) != failure.CodeCancelled {
					t.Errorf("cancelled dial = %v", err)
				}
			case <-time.After(time.Second):
				t.Error("cancelled dial still waiting for PTY")
			}
		})
	}
}

func TestConcurrentClose(t *testing.T) {
	t.Parallel()
	srv := start(t, signer(t))
	s, err := dial(t, ssh.Options{KnownHosts: filepath.Join(t.TempDir(), "kh"), HostKeys: ssh.AcceptNew}, srv.addr, auth)
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			if err := s.Close(); err != nil {
				t.Errorf("close = %v", err)
			}
		})
	}
	wg.Wait()
}

func TestUnreachableIsRetried(t *testing.T) {
	t.Parallel()
	ln, _ := net.Listen("tcp", "127.0.0.1:0")
	addr := ln.Addr().String()
	_ = ln.Close() // nothing listens: connection refused
	d, _ := ssh.New(ssh.Options{KnownHosts: filepath.Join(t.TempDir(), "kh"), Timeout: time.Second})
	var calls atomic.Int32
	r := transport.Retrying{Dialer: counting{d, &calls}, Retries: 2, Backoff: time.Millisecond}
	_, err := r.Dial(t.Context(), target(addr), auth, transport.Window{})
	if failure.Primary(err) != failure.CodeUnreachable || calls.Load() != 3 {
		t.Fatalf("err = %v after %d calls", err, calls.Load())
	}
}

type counting struct {
	transport.Dialer
	n *atomic.Int32
}

func (c counting) Dial(ctx context.Context, t transport.Target, a transport.Auth, w transport.Window) (transport.Connection, error) {
	c.n.Add(1)
	return c.Dialer.Dial(ctx, t, a, w)
}

func TestJumpHost(t *testing.T) {
	t.Parallel()
	jump := start(t, signer(t))
	dev := start(t, signer(t))
	kh := filepath.Join(t.TempDir(), "known_hosts")
	jumpAuth := auth
	d, err := ssh.New(ssh.Options{
		KnownHosts: kh, HostKeys: ssh.AcceptNew, Jump: "ops@" + jump.addr, JumpAuth: &jumpAuth,
	})
	if err != nil {
		t.Fatal(err)
	}
	jumpAuth = transport.Auth{} // The dialer must own its original options.
	conn, err := d.Dial(t.Context(), target(dev.addr), auth, transport.Window{Width: 511, Height: 24})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Stream.Close()
	if !conn.PasswordUsed {
		t.Error("destination password use missing")
	}
	readUntil(t, conn.Stream, "sw1#")
	if jump.forward.Load() != 1 {
		t.Errorf("jump forwarded %d connections", jump.forward.Load())
	}
}

func TestReplaceAfterHostKeyAlgorithmChanges(t *testing.T) {
	t.Parallel()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	next, err := xssh.NewSignerFromKey(key)
	if err != nil {
		t.Fatal(err)
	}
	srv := start(t, next)
	kh := filepath.Join(t.TempDir(), "known_hosts")
	line := knownhosts.Line([]string{srv.addr}, signer(t).PublicKey()) + "\n"
	if err := os.WriteFile(kh, []byte(line), 0o600); err != nil {
		t.Fatal(err)
	}
	s, err := dial(t, ssh.Options{KnownHosts: kh, HostKeys: ssh.Replace}, srv.addr, auth)
	if err != nil {
		t.Fatal(err)
	}
	_ = s.Close()
	s, err = dial(t, ssh.Options{KnownHosts: kh}, srv.addr, auth)
	if err != nil {
		t.Fatal(err)
	}
	_ = s.Close()
}

func TestMissingCredentialsBeforeNetwork(t *testing.T) {
	t.Parallel()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()
	_, err = dial(t, ssh.Options{KnownHosts: filepath.Join(t.TempDir(), "kh")}, addr, transport.Auth{})
	if failure.Primary(err) != failure.CodeNoCreds {
		t.Fatalf("invalid credentials: %v", err)
	}
}

func TestJumpValidatedBeforeDial(t *testing.T) {
	t.Parallel()
	for _, jump := range []string{"ops@host:22trailing", "host:0", "host:65536", "user@", "a@b@c", "host:bad", "host\nname", "[bad", ":22", "@host", "host:-3"} {
		if _, err := ssh.New(ssh.Options{Jump: jump}); failure.Primary(err) != failure.CodeInvalid {
			t.Errorf("invalid jump %q accepted", jump)
		}
	}
	for _, jump := range []string{"user@host:22", "[2001:db8::1]:22", "2001:db8::1", "host"} {
		if _, err := ssh.New(ssh.Options{Jump: jump}); err != nil {
			t.Errorf("valid jump %q: %v", jump, err)
		}
	}
}
