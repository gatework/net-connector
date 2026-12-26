package connector

import (
	"context"
	"crypto/rand"
	"errors"
	"log/slog"
	"maps"
	"slices"
	"time"

	"github.com/gatework/net-connector/driver"
	"github.com/gatework/net-connector/internal/extension"
	"github.com/gatework/net-connector/terminal"
	"github.com/gatework/net-connector/transfer"
	"github.com/gatework/net-connector/transport"
	"github.com/gatework/netops/credential"
	"github.com/gatework/netops/device"
	"github.com/gatework/netops/failure"
	"github.com/gatework/netops/ops"
)

// Options configure a Dialer.
type Options struct {
	// Registry resolves device platforms; required.
	Registry *driver.Registry
	// Credentials supplies device credentials; required.
	Credentials credential.Provider
	// Transport opens streams, normally an SSH dialer wrapped in
	// transport.Retrying; required.
	Transport transport.Dialer
	// Port overrides the transport's default port.
	Port int
	// TransportFor, when set, picks the transport per device, such as
	// Telnet for a device group without SSH; a nil result uses Transport.
	TransportFor func(device.Device) transport.Dialer
	// PortFor, when set, overrides Port per device; zero uses Port.
	PortFor func(device.Device) int
	// PerDevice bounds concurrent connections (including SFTP) to an address,
	// so batch jobs do not exhaust a device's VTY lines; zero means no
	// bound. A Dial waits for a free slot until ctx ends.
	PerDevice int
	// Identity checks the hostname the prompt shows against
	// device.Device.Name, so a reassigned address is not configured as the
	// wrong device.
	Identity IdentityPolicy
	// Policies run in registration order after built-in checks.
	Policies []Policy
	// Observe is nil by default. No events are buffered or persisted.
	Observe Observer
	// Timeout bounds one command; zero means 2 minutes.
	Timeout time.Duration
	// MaxOutput bounds the login banner, each response and each SFTP
	// download in bytes; zero means 64 MiB.
	MaxOutput int
	// Preparation adds commands sent after login, per platform key, for
	// tool-specific terminal settings. NewDialer copies the map and commands.
	Preparation map[string][]string
	Logger      *slog.Logger
	// Receiver receives device uploads for TFTP backups, normally a
	// transfer/tftp.Server; nil disables Backup ViaTFTP.
	Receiver transfer.Receiver
	// Recorder opens one application-owned destination per session.
	// Nil disables recording.
	Recorder terminal.Recorder
	Now      func() time.Time
}

// IdentityPolicy is what a session does when the device's hostname is not
// the inventory name.
type IdentityPolicy uint8

// Identity policies.
const (
	// IdentityOff does not compare.
	IdentityOff IdentityPolicy = iota
	// IdentityWarn logs a mismatch.
	IdentityWarn
	// IdentityEnforce requires a confirmed identity for every change. Reads proceed.
	IdentityEnforce
)

// Dialer opens sessions. It is safe for concurrent use.
type Dialer struct {
	o     Options
	slots *Limiter
}

// NewDialer validates the options.
func NewDialer(o Options) (*Dialer, error) {
	if o.Registry == nil || extension.Nil(o.Credentials) || extension.Nil(o.Transport) {
		return nil, failure.New(failure.CodeInvalid, "connector: registry, credentials and transport are required")
	}
	if extension.Nil(o.Receiver) {
		o.Receiver = nil
	}
	if o.Logger == nil {
		o.Logger = slog.New(slog.DiscardHandler)
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.Port < 0 || o.Port > 65535 {
		return nil, failure.New(failure.CodeInvalid, "connector: port")
	}
	slots, err := NewLimiter(0, o.PerDevice)
	if err != nil {
		return nil, err
	}
	if o.Identity > IdentityEnforce {
		return nil, failure.New(failure.CodeInvalid, "connector: identity").Because("identity_policy")
	}
	o.Policies = slices.Clone(o.Policies)
	if slices.ContainsFunc(o.Policies, func(p Policy) bool { return p == nil }) {
		return nil, failure.New(failure.CodeInvalid, "connector: nil policy")
	}
	o.Preparation = maps.Clone(o.Preparation)
	for platform, commands := range o.Preparation {
		o.Preparation[platform] = slices.Clone(commands)
	}
	return &Dialer{o: o, slots: slots}, nil
}

// CanConnect reports whether credentials exist for dev.
func (d *Dialer) CanConnect(ctx context.Context, dev device.Device) bool {
	_, err := d.credentials(ctx, dev)
	return err == nil
}

// Dial opens and logs in a session to dev. The caller must Close it.
func (d *Dialer) Dial(ctx context.Context, dev device.Device) (session *Session, err error) {
	s := d.newSession(dev)
	ctx = s.start(ctx, OpLogin)
	// Until the completion observer returns the caller has no session
	// handle. An abnormal exit here must still relinquish the device slot.
	finished := false
	defer func() {
		if !finished && session != nil {
			_ = session.CloseContext(ctx)
		}
	}()
	defer func() {
		s.finish(ctx, err)
		finished = true
		if session != nil {
			go session.retireOnDisconnect(cleanupContext(ctx))
		}
	}()
	drv, err := d.o.Registry.Lookup(dev.Platform)
	if err != nil {
		return nil, failure.Wrap(failure.CodeUnsupported, "connector: platform", err)
	}
	s.drv = drv
	s.candidatePlatform = s.hasCandidate()
	s.inspector, _ = driver.As[driver.PromptInspector](drv)
	if err := d.connect(ctx, s, drv.Grammar()); err != nil {
		return nil, err
	}
	defer func() {
		if session == nil {
			err = errors.Join(err, s.CloseContext(ctx))
		}
	}()
	if err := d.initialize(ctx, s); err != nil {
		return nil, err
	}
	s.emit(ctx, Event{Kind: SessionReady, Role: safeRole(s.State().Role), Writable: s.State().Writable && !s.identityMismatch})
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return s, nil
}

// Open runs fn with a logged-in session to dev and closes it. It reports
// the operation error and the stream close error separately.
func (d *Dialer) Open(ctx context.Context, dev device.Device, fn func(context.Context, *Session) error) (opErr, closeErr error) {
	s, err := d.Dial(ctx, dev)
	if err != nil {
		return err, nil
	}
	defer func() { closeErr = s.CloseContext(ctx) }()
	return fn(ctx, s), nil
}

// Port adapts the dialer to the netops ops.Dialer port.
func (d *Dialer) Port() ops.Dialer { return port{d} }

func (d *Dialer) credentials(ctx context.Context, dev device.Device) (credential.Credentials, error) {
	const op = "connector: credentials"
	if err := ctx.Err(); err != nil {
		return credential.Credentials{}, extension.Failure(op, err, "")
	}
	cr, err := d.o.Credentials.Lookup(ctx, dev.Clone())
	if err == nil {
		err = ctx.Err()
	}
	if err == nil {
		return cr, nil
	}
	var coded failure.Coded
	if errors.As(err, &coded) || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return credential.Credentials{}, extension.Failure(op, err, "")
	}
	return credential.Credentials{}, failure.Wrap(failure.CodeNoCreds, op, err)
}

func (d *Dialer) newSession(dev device.Device) *Session {
	s := &Session{dev: dev.Clone(), now: d.o.Now, log: d.o.Logger, rcv: d.o.Receiver}
	s.life.observe, s.life.policies = d.o.Observe, d.o.Policies
	if s.instrumented() {
		s.life.id = rand.Text()
	}
	s.state.Store(&driver.LoginState{Writable: true})
	return s
}

func (d *Dialer) connect(ctx context.Context, s *Session, g terminal.Grammar) (err error) {
	s.emit(ctx, Event{Kind: SlotWaiting})
	shared, _ := ctx.Value(limiterKey{}).(*Limiter)
	s.limits = connectionLimits{local: d.slots, shared: shared}
	s.release, err = s.limits.reserve(ctx, s.dev.Mgmt, true)
	if err != nil {
		return err
	}
	// A tap may end the login goroutine with runtime.Goexit. Transfer
	// ownership of the slot and terminal only after login returns.
	connected := false
	defer func() {
		if !connected {
			if closeErr := s.disconnect(ctx); closeErr != nil {
				err = errors.Join(err, closeErr)
			}
		}
	}()
	s.emit(ctx, Event{Kind: SlotAcquired})
	if err := s.check(ctx, Check{Phase: CheckOperation}); err != nil {
		return err
	}
	conn, err := d.transport(s.dev)
	if err != nil {
		return err
	}
	if err := d.login(ctx, s, conn, g); err != nil {
		return err
	}
	connected = true
	return nil
}

func (d *Dialer) initialize(ctx context.Context, s *Session) error {
	if li, ok := driver.As[driver.LoginInspector](s.drv); ok {
		state, err := li.AfterLogin(s.t.Banner(), s.t.Prompt())
		if err != nil {
			return failure.Wrap(failure.CodeProtocol, "connector: login state", err)
		}
		s.updateRole(ctx, state)
	}
	s.checkIdentity(ctx, d.o.Identity)
	s.emit(ctx, Event{Kind: IdentityChecked, Writable: s.State().Writable && !s.identityMismatch})
	commands := d.o.Preparation[s.dev.Platform]
	for _, cmd := range commands {
		if err := s.requireRead(cmd); err != nil {
			return err
		}
	}
	if len(commands) > 0 {
		if err := s.op(ctx, OpCommand, readCommands(commands), false, func(ctx context.Context) error {
			for _, cmd := range commands {
				r, err := s.t.Run(ctx, terminal.Command{Text: cmd})
				if err != nil {
					return err
				}
				if !r.OK() {
					return rejected("connector: preparation", r)
				}
			}
			return nil
		}); err != nil {
			return err
		}
	}
	return s.check(ctx, Check{Phase: CheckReady})
}

// deviceTransport binds the selected transport and endpoint to one session.
type deviceTransport struct {
	dialer transport.Dialer
	target transport.Target
}

func (d *Dialer) transport(dev device.Device) (deviceTransport, error) {
	t := d.o.Transport
	if d.o.TransportFor != nil {
		if c := d.o.TransportFor(dev.Clone()); !extension.Nil(c) {
			t = c
		}
	}
	port := d.o.Port
	if d.o.PortFor != nil {
		if p := d.o.PortFor(dev.Clone()); p != 0 {
			if p < 0 || p > 65535 {
				return deviceTransport{}, failure.New(failure.CodeInvalid, "connector: route port")
			}
			port = p
		}
	}
	return deviceTransport{dialer: t, target: transport.Target{Host: dev.Mgmt.String(), Port: port}}, nil
}

// login transfers ownership only after terminal construction succeeds.
func (d *Dialer) login(ctx context.Context, s *Session, conn deviceTransport, g terminal.Grammar) error {
	cr, err := d.credentials(ctx, s.dev)
	if err != nil {
		return err
	}
	link, err := transport.Dial(s.trace(ctx), conn.dialer, conn.target, transportAuth(cr), transport.Window{Width: g.LineWidth(), Height: 24})
	if err != nil {
		return err
	}
	opts := terminal.Options{Timeout: d.o.Timeout, MaxOutput: d.o.MaxOutput, Logger: d.o.Logger, Recorder: d.o.Recorder,
		Label: s.dev.Label(), Now: d.o.Now, Guard: s.guard, ValidateCommand: s.checkRaw, AllowWrite: s.allowWrite}
	if s.life.observe != nil {
		opts.Observe = s.terminalEvent
	}
	if s.inspector != nil {
		opts.PromptChanged = s.refreshRole
		opts.Recheck = s.recheckRole
	}
	t, err := terminal.New(link.Stream, g, terminal.Credentials{Username: cr.Username, Password: cr.Password, Enable: cr.EnablePassword, PasswordUsed: link.PasswordUsed}, opts)
	if err != nil {
		if failure.Reason(err) == string(terminal.ReasonNilStream) {
			return err
		}
		return errors.Join(err, closeError(link.Stream.Close()))
	}
	s.t = t
	if err := t.Login(ctx); err != nil {
		return err
	}
	s.fetch = d.fetcher(s.dev, conn.target, link.Fetcher)
	return nil
}

type port struct{ d *Dialer }

func (p port) Open(ctx context.Context, dev device.Device, fn func(context.Context, ops.Session) error) (error, error) {
	return p.d.Open(ctx, dev, func(ctx context.Context, s *Session) error { return fn(ctx, s) })
}

func (p port) CanConnect(ctx context.Context, dev device.Device) bool {
	return p.d.CanConnect(ctx, dev)
}

// fetcher binds a pull to the established route and the original endpoint.
func (d *Dialer) fetcher(dev device.Device, target transport.Target, f transport.Fetcher) func(context.Context, string) ([]byte, error) {
	if extension.Nil(f) {
		return nil
	}
	limit := int64(d.o.MaxOutput)
	if limit <= 0 {
		limit = 64 << 20
	}
	return func(ctx context.Context, path string) ([]byte, error) {
		cr, err := d.credentials(ctx, dev)
		if err != nil {
			return nil, err
		}
		dst := &download{limit: limit}
		n, err := f.Fetch(ctx, target, transportAuth(cr), path, dst, limit)
		return dst.verify(n, err)
	}
}

func transportAuth(cr credential.Credentials) transport.Auth {
	return transport.Auth{Username: cr.Username, Password: cr.Password, IdentityFile: cr.IdentityFile, Passphrase: cr.KeyPassphrase}
}
