// Package ssh is the SSH transport, built on golang.org/x/crypto/ssh with
// skeema/knownhosts for host key verification. Jump hosts are chained in
// process; no ssh binary or PTY is involved.
package ssh

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	xssh "golang.org/x/crypto/ssh"

	"github.com/gatework/net-connector/transport"
	"github.com/gatework/netops/failure"
)

// Options configure the SSH transport.
type Options struct {
	// KnownHosts is the known_hosts file; empty means ~/.ssh/known_hosts.
	KnownHosts string
	// HostKeys decides what to do with unknown or changed host keys.
	HostKeys Policy
	// Jump is an optional jump host, "user@host:port". It authenticates
	// with the same Auth unless JumpAuth is set.
	Jump     string
	JumpAuth *transport.Auth
	// Legacy enables the insecure key exchanges, ciphers and host key
	// algorithms that old network devices still require. Enable it per
	// device group, not globally.
	Legacy bool
	// Timeout bounds dialing through shell startup, including a jump host; zero means 30s.
	Timeout time.Duration
	// KeepAlive sends keepalive requests at this interval; zero means 30s,
	// negative disables.
	KeepAlive time.Duration
}

// Dialer is the SSH transport. It is immutable and safe for concurrent use.
type Dialer struct {
	o     Options
	trust *trust
}

var _ transport.Dialer = (*Dialer)(nil)

// New validates the options. Policy Replace requires an explicit
// KnownHosts, so the user's own file is never rewritten implicitly.
func New(o Options) (*Dialer, error) {
	if o.HostKeys == "" {
		o.HostKeys = Strict
	}
	if !o.HostKeys.valid() {
		return nil, failure.New(failure.CodeInvalid, "ssh: host key policy")
	}
	explicit := o.KnownHosts != ""
	if !explicit {
		home, err := os.UserHomeDir()
		if err != nil {
			return nil, failure.Wrap(failure.CodeInvalid, "ssh: known_hosts", err)
		}
		o.KnownHosts = home + "/.ssh/known_hosts"
	}
	if o.HostKeys == Replace && !explicit {
		return nil, failure.New(failure.CodeInvalid, "ssh: replace needs an explicit known_hosts")
	}
	if o.Timeout <= 0 {
		o.Timeout = 30 * time.Second
	}
	if o.KeepAlive == 0 {
		o.KeepAlive = 30 * time.Second
	}
	return &Dialer{o: o, trust: &trust{path: o.KnownHosts, policy: o.HostKeys}}, nil
}

// Dial connects, authenticates, requests a PTY of size w and starts a
// shell.
func (d *Dialer) Dial(ctx context.Context, t transport.Target, a transport.Auth, w transport.Window) (io.ReadWriteCloser, error) {
	ctx, cancel := context.WithTimeout(ctx, d.o.Timeout)
	defer cancel()

	client, root, err := d.connect(ctx, t, a)
	if err != nil {
		return nil, err
	}
	stop := context.AfterFunc(ctx, func() { _ = root.Close() })
	s, err := d.open(root, client, w)
	stopped := stop()
	if err == nil && stopped && ctx.Err() == nil {
		return s, nil
	}
	if s != nil {
		_ = s.Close()
	} else {
		_ = root.Close()
	}
	if ctx.Err() != nil {
		err = transport.Classify("ssh: dial", ctx.Err())
	}
	return nil, transport.AfterAuthentication(err)
}

// Connect authenticates a channel client using the same host-key, jump and
// credential policy as Dial. The caller owns the returned connection and
// must close it, including on cancellation after Connect returns.
func (d *Dialer) Connect(ctx context.Context, t transport.Target, a transport.Auth) (*xssh.Client, io.Closer, error) {
	c, root, err := d.connect(ctx, t, a)
	if err != nil {
		return nil, nil, err
	}
	return c, root, nil
}

func (d *Dialer) open(root net.Conn, client *xssh.Client, window transport.Window) (*stream, error) {
	sess, err := client.NewSession()
	if err != nil {
		return nil, failure.Wrap(failure.CodeClosed, "ssh: session", err)
	}
	in, err := sess.StdinPipe()
	if err != nil {
		return nil, failure.Wrap(failure.CodeInternal, "ssh: stdin", err)
	}
	r, pw := io.Pipe()
	sess.Stdout, sess.Stderr = pw, pw
	term := window.Type
	if term == "" {
		term = "vt100"
	}
	modes := xssh.TerminalModes{xssh.ECHO: 1, xssh.TTY_OP_ISPEED: 38400, xssh.TTY_OP_OSPEED: 38400}
	if err := sess.RequestPty(term, max(window.Height, 24), max(window.Width, 80), modes); err != nil {
		return nil, failure.Wrap(failure.CodeProtocol, "ssh: pty", err)
	}
	if err := sess.Shell(); err != nil {
		return nil, failure.Wrap(failure.CodeProtocol, "ssh: shell", err)
	}
	s := &stream{in: in, out: r, pw: pw, root: root, done: make(chan struct{})}
	s.work.Go(func() { s.wait(sess) })
	if d.o.KeepAlive > 0 {
		s.work.Go(func() { s.keepAlive(client, d.o.KeepAlive) })
	}
	return s, nil
}

func newClient(conn net.Conn, addr string, cfg *xssh.ClientConfig) (*xssh.Client, error) {
	cc, chans, reqs, err := xssh.NewClientConn(conn, addr, cfg)
	if err != nil {
		return nil, classifyHandshake(err)
	}
	return xssh.NewClient(cc, chans, reqs), nil
}

func (d *Dialer) config(ctx context.Context, addr string, a transport.Auth, offered *bool) (*xssh.ClientConfig, error) {
	methods, err := authMethods(a, offered)
	if err != nil {
		return nil, err
	}
	cfg := &xssh.ClientConfig{
		User: a.Username,
		Auth: methods,
		HostKeyCallback: func(hostname string, remote net.Addr, key xssh.PublicKey) error {
			return d.trust.verify(ctx, hostname, remote, key)
		},
		HostKeyAlgorithms: d.trust.algorithms(addr, d.o.Legacy),
	}
	if d.o.Legacy {
		sup, ins := xssh.SupportedAlgorithms(), xssh.InsecureAlgorithms()
		cfg.KeyExchanges = slices.Concat(sup.KeyExchanges, ins.KeyExchanges)
		cfg.Ciphers = slices.Concat(sup.Ciphers, ins.Ciphers)
		cfg.MACs = slices.Concat(sup.MACs, ins.MACs)
	}
	return cfg, nil
}

func authMethods(a transport.Auth, offered *bool) ([]xssh.AuthMethod, error) {
	var methods []xssh.AuthMethod
	if a.IdentityFile != "" {
		key, err := os.ReadFile(a.IdentityFile)
		if err != nil {
			return nil, failure.Wrap(failure.CodeNoCreds, "ssh: identity", err)
		}
		var signer xssh.Signer
		if a.Passphrase.Empty() {
			signer, err = xssh.ParsePrivateKey(key)
		} else {
			signer, err = xssh.ParsePrivateKeyWithPassphrase(key, []byte(a.Passphrase.Reveal()))
		}
		if err != nil {
			return nil, failure.Wrap(failure.CodeNoCreds, "ssh: identity", err)
		}
		methods = append(methods, xssh.PublicKeysCallback(func() ([]xssh.Signer, error) {
			*offered = true
			return []xssh.Signer{signer}, nil
		}))
	}
	if !a.Password.Empty() {
		// x/crypto calls authentication methods sequentially. Both methods
		// draw from the same one-use password, fresh for each SSH peer.
		var sent bool
		password := func() (string, error) {
			if sent {
				return "", failure.New(failure.CodeAuth, "ssh: authenticate")
			}
			sent, *offered = true, true
			return a.Password.Reveal(), nil
		}
		methods = append(methods, xssh.PasswordCallback(password), xssh.KeyboardInteractive(func(_, _ string, questions []string, echoes []bool) ([]string, error) {
			if len(questions) == 0 {
				return []string{}, nil // A server may send an informational message.
			}
			if len(questions) != 1 || len(echoes) != 1 || echoes[0] {
				return nil, failure.New(failure.CodeAuth, "ssh: authenticate")
			}
			secret, err := password()
			if err != nil {
				return nil, err
			}
			return []string{secret}, nil
		}))
	}
	if len(methods) == 0 {
		return nil, failure.New(failure.CodeNoCreds, "ssh: no credentials")
	}
	return methods, nil
}

func classifyHandshake(err error) error {
	if coded, ok := errors.AsType[*failure.Error](err); ok {
		return coded
	}
	if _, ok := errors.AsType[*xssh.AlgorithmNegotiationError](err); ok {
		return failure.Wrap(failure.CodeProtocol, "ssh: handshake", err).Because("no_common_algorithm")
	}
	if strings.Contains(err.Error(), "unable to authenticate") {
		return failure.Wrap(failure.CodeAuth, "ssh: authenticate", err)
	}
	if _, ok := errors.AsType[net.Error](err); ok || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, net.ErrClosed) {
		return transport.Classify("ssh: handshake", err)
	}
	return failure.Wrap(failure.CodeProtocol, "ssh: handshake", err)
}

func parseJump(s string) (transport.Target, string, error) {
	user, hostport, ok := strings.Cut(s, "@")
	if !ok {
		user, hostport = "", s
	}
	host, port := hostport, 0
	if h, p, err := net.SplitHostPort(hostport); err == nil {
		host = h
		if _, err := fmt.Sscanf(p, "%d", &port); err != nil {
			return transport.Target{}, "", failure.New(failure.CodeInvalid, "ssh: jump host")
		}
	}
	if host == "" {
		return transport.Target{}, "", failure.New(failure.CodeInvalid, "ssh: jump host")
	}
	return transport.Target{Host: host, Port: port}, user, nil
}

// stream joins the session's stdin and output into one ReadWriteCloser.
// Close interrupts a blocked Read.
type stream struct {
	in       io.WriteCloser
	out      *io.PipeReader
	pw       *io.PipeWriter
	root     io.Closer
	once     sync.Once
	work     sync.WaitGroup
	closeErr error
	done     chan struct{}
}

func (s *stream) Read(p []byte) (int, error)  { return s.out.Read(p) }
func (s *stream) Write(p []byte) (int, error) { return s.in.Write(p) }

func (s *stream) Close() error {
	s.once.Do(func() {
		close(s.done)
		// Release both the SSH transport and any blocked stdout/stderr
		// copy before joining the goroutines started by this stream.
		err := s.root.Close()
		_ = s.out.Close()
		s.work.Wait()
		if !errors.Is(err, net.ErrClosed) {
			s.closeErr = err
		}
	})
	return s.closeErr
}

// wait ends the output when the shell exits.
func (s *stream) wait(sess *xssh.Session) {
	_ = sess.Wait()
	_ = s.pw.Close()
}

func (s *stream) keepAlive(c *xssh.Client, every time.Duration) {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-s.done:
			return
		case <-t.C:
			if _, _, err := c.SendRequest("keepalive@openssh.com", true, nil); err != nil {
				_ = s.pw.CloseWithError(err)
				return
			}
		}
	}
}

// connect opens an authenticated connection through the configured jump host.
func (d *Dialer) connect(ctx context.Context, t transport.Target, a transport.Auth) (*xssh.Client, net.Conn, error) {
	ctx, cancel := context.WithTimeout(ctx, d.o.Timeout)
	defer cancel()
	first, firstAuth := t, a
	if d.o.Jump != "" {
		jump, user, err := parseJump(d.o.Jump)
		if err != nil {
			return nil, nil, err
		}
		first = jump
		if d.o.JumpAuth != nil {
			firstAuth = *d.o.JumpAuth
		}
		if user != "" {
			firstAuth.Username = user
		}
	}

	var offered bool
	firstConfig, err := d.config(ctx, first.Address(22), firstAuth, &offered)
	if err != nil {
		return nil, nil, err
	}
	var targetConfig *xssh.ClientConfig
	if d.o.Jump != "" {
		targetConfig, err = d.config(ctx, t.Address(22), a, &offered)
		if err != nil {
			return nil, nil, err
		}
	}

	var tcp net.Dialer
	root, err := tcp.DialContext(ctx, "tcp", first.Address(22))
	if err != nil {
		return nil, nil, transport.Classify("ssh: connect", err)
	}

	stop := context.AfterFunc(ctx, func() { _ = root.Close() })
	client, err := func() (*xssh.Client, error) {
		client, err := newClient(root, first.Address(22), firstConfig)
		if err != nil {
			return nil, err
		}
		if targetConfig != nil {
			remote, err := client.DialContext(ctx, "tcp", t.Address(22))
			if err != nil {
				return nil, transport.Classify("ssh: connect", err)
			}
			client, err = newClient(remote, t.Address(22), targetConfig)
			if err != nil {
				return nil, err
			}
		}
		return client, nil
	}()
	stopped := stop()
	if err != nil || !stopped || ctx.Err() != nil {
		_ = root.Close()
		if ctx.Err() != nil {
			err = transport.Classify("ssh: fetch", ctx.Err())
		}
		if offered {
			err = transport.AfterAuthentication(err)
		}
		return nil, nil, err
	}
	return client, root, nil
}
