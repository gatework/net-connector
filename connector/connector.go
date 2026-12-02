package connector

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"slices"
	"sync"
	"time"

	"github.com/gatework/expect"
	"github.com/gatework/expect/record"
	"github.com/gatework/net-connector/driver"
	"github.com/gatework/net-connector/terminal"
	"github.com/gatework/net-connector/transfer"
	"github.com/gatework/net-connector/transport"
	"github.com/gatework/netops/capture"
	"github.com/gatework/netops/change"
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
	// PerDevice bounds the concurrent sessions to one management address,
	// so batch jobs do not exhaust a device's VTY lines; zero means no
	// bound. A Dial waits for a free slot until ctx ends.
	PerDevice int
	// Identity checks the hostname the prompt shows against
	// device.Device.Name, so a reassigned address is not configured as the
	// wrong device.
	Identity IdentityPolicy
	// Hooks observe and may veto the session lifecycle, every operation
	// and every command, in order; see Hooks.
	Hooks []Hooks
	// Timeout bounds one command; zero means 2 minutes.
	Timeout time.Duration
	// MaxOutput bounds one response; zero means 64 MiB.
	MaxOutput int
	// Preparation adds commands sent after login, per platform key, for
	// tool-specific terminal settings.
	Preparation map[string][]string
	Logger      *slog.Logger
	// Receiver receives device uploads for TFTP backups, normally a
	// transfer/tftp.Server; nil disables Backup ViaTFTP.
	Receiver transfer.Receiver
	// Recorder keeps a transcript per session, labelled with the device;
	// nil uses the EXPECT_RECORD_* environment defaults (on, under
	// ~/.local/share/gatework/expect) and record.Disabled() turns recording off.
	Recorder *record.Recorder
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
	// IdentityEnforce refuses every change on a mismatch; reads proceed.
	IdentityEnforce
)

// Dialer opens sessions. It is safe for concurrent use.
type Dialer struct {
	o     Options
	slots *slots
}

// NewDialer validates the options.
func NewDialer(o Options) (*Dialer, error) {
	if o.Registry == nil || o.Credentials == nil || o.Transport == nil {
		return nil, failure.New(failure.CodeInvalid, "connector: registry, credentials and transport are required")
	}
	if o.Logger == nil {
		o.Logger = slog.New(slog.DiscardHandler)
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.PerDevice < 0 {
		return nil, failure.New(failure.CodeInvalid, "connector: negative PerDevice")
	}
	return &Dialer{o: o, slots: newSlots(o.PerDevice)}, nil
}

// CanConnect reports whether credentials exist for dev.
func (d *Dialer) CanConnect(ctx context.Context, dev device.Device) bool {
	_, err := d.o.Credentials.Lookup(ctx, dev)
	return err == nil
}

// Dial opens and logs in a session to dev. The caller must Close it.
func (d *Dialer) Dial(ctx context.Context, dev device.Device) (*Session, error) {
	drv, err := d.o.Registry.Lookup(dev.Platform)
	if err != nil {
		return nil, failure.Wrap(failure.CodeUnsupported, "connector: platform", err)
	}
	release, err := d.slots.acquire(ctx, dev.Mgmt.String())
	if err != nil {
		return nil, err
	}
	hooks := chain(d.o.Hooks)
	op := Operation{Kind: OpLogin, Device: dev.Clone(), Platform: dev.Platform}
	start := d.o.Now()
	var s *Session
	if err = hooks.before(ctx, op); err == nil {
		s, err = d.dial(ctx, dev, drv)
	}
	hooks.after(ctx, op, outcome(err, nil, d.o.Now().Sub(start)))
	if err != nil {
		release()
		return nil, err
	}
	s.release = release
	if err := hooks.open(ctx, s); err != nil {
		return nil, errors.Join(err, s.CloseContext(ctx))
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

func (d *Dialer) transport(dev device.Device) (transport.Dialer, int) {
	t := d.o.Transport
	if d.o.TransportFor != nil {
		if c := d.o.TransportFor(dev); c != nil {
			t = c
		}
	}
	port := d.o.Port
	if d.o.PortFor != nil {
		if p := d.o.PortFor(dev); p > 0 {
			port = p
		}
	}
	return t, port
}

func (d *Dialer) dial(ctx context.Context, dev device.Device, drv driver.Driver) (*Session, error) {
	g := drv.Grammar()

	tr := &tracker{dev: dev.Clone(), hooks: d.o.Hooks, op: OpLogin}
	t, err := d.login(ctx, dev, g, tr)
	if err != nil {
		return nil, err
	}
	tr.op = ""
	s := &Session{dev: dev.Clone(), drv: drv, t: t, tr: tr, now: d.o.Now, log: d.o.Logger, rcv: d.o.Receiver, state: driver.LoginState{Writable: true}}
	if li, ok := driver.As[driver.LoginInspector](drv); ok {
		if s.state, err = li.AfterLogin(t.Banner(), t.Prompt()); err != nil {
			return nil, errors.Join(failure.Wrap(failure.CodeProtocol, "connector: login state", err), closeError(t.Close()))
		}
	}
	s.fetch = d.fetcher(dev)
	s.checkIdentity(ctx, d.o.Identity)
	for _, command := range d.o.Preparation[dev.Platform] {
		if _, err := s.Show(ctx, command); err != nil {
			return nil, errors.Join(err, s.CloseContext(ctx))
		}
	}
	d.o.Logger.DebugContext(ctx, "connector: logged in", "device", dev.Label(), "platform", dev.Platform, "mode", t.Mode().String())
	return s, nil
}

// login opens a stream to dev and logs in with grammar g; tr feeds the
// command hooks.
func (d *Dialer) login(ctx context.Context, dev device.Device, g terminal.Grammar, trk *tracker) (*terminal.Session, error) {
	cr, err := d.o.Credentials.Lookup(ctx, dev)
	if err != nil {
		if _, ok := errors.AsType[*failure.Error](err); ok {
			return nil, err
		}
		return nil, failure.Wrap(failure.CodeNoCreds, "connector: credentials", err)
	}
	tr, port := d.transport(dev)
	stream, err := tr.Dial(ctx,
		transport.Target{Host: dev.Mgmt.String(), Port: port},
		transport.Auth{Username: cr.Username, Password: cr.Password, IdentityFile: cr.IdentityFile, Passphrase: cr.KeyPassphrase},
		transport.Window{Width: g.LineWidth(), Height: 24})
	if err != nil {
		return nil, err
	}
	guard, observe := trk.terminalHooks()
	t, err := terminal.New(stream, g,
		terminal.Credentials{Username: cr.Username, Password: cr.Password, Enable: cr.EnablePassword},
		terminal.Options{Timeout: d.o.Timeout, MaxOutput: d.o.MaxOutput, Logger: d.o.Logger, Recorder: d.o.Recorder, Label: dev.Label(), Now: d.o.Now, Observe: observe, Guard: guard})
	if err != nil {
		return nil, errors.Join(err, stream.Close())
	}
	if err := t.Login(ctx); err != nil {
		return nil, errors.Join(err, closeError(t.Close()))
	}
	return t, nil
}

type port struct{ d *Dialer }

func (p port) Open(ctx context.Context, dev device.Device, fn func(context.Context, ops.Session) error) (error, error) {
	return p.d.Open(ctx, dev, func(ctx context.Context, s *Session) error { return fn(ctx, s) })
}

func (p port) CanConnect(ctx context.Context, dev device.Device) bool {
	return p.d.CanConnect(ctx, dev)
}

// Session is one logged-in device session. It is not safe for concurrent
// use; a concurrent call fails with CodeBusy.
type Session struct {
	dev   device.Device
	drv   driver.Driver
	t     *terminal.Session
	tr    *tracker
	state driver.LoginState
	now   func() time.Time
	log   *slog.Logger
	rcv   transfer.Receiver
	// identity, when set, refuses changes: the device is not the one the
	// inventory names.
	identity  error
	release   func()
	operation sync.Mutex // held across one complete device operation, including hooks and cleanup
	closeOnce sync.Once
	closeErr  error
	// pending is when a "commit confirmed" this session made rolls back.
	pending time.Time
	// fetch pulls a device file over the session's transport, when it
	// implements transport.Fetcher.
	fetch func(ctx context.Context, path string, w io.Writer) (int64, error)
}

var (
	_ ops.Session      = (*Session)(nil)
	_ ops.ConfigReader = (*Session)(nil)
)

// Device returns the device.
func (s *Session) Device() device.Device { return s.dev.Clone() }

// Driver returns the platform driver.
func (s *Session) Driver() driver.Driver { return s.drv }

// State returns what the platform learned at login, such as an HA role.
func (s *Session) State() driver.LoginState { return s.state }

// Prompt returns the current prompt.
func (s *Session) Prompt() string { return s.t.Prompt() }

// Host returns the hostname learned from the prompt.
func (s *Session) Host() string { return s.t.Host() }

// logoutTimeout bounds the logout Close attempts.
const logoutTimeout = 10 * time.Second

// Close is CloseContext without a caller context.
func (s *Session) Close() error { return s.CloseContext(context.Background()) }

// CloseContext leaves configuration mode, logs out so the device frees its
// line, and closes the stream. The logout is bounded by logoutTimeout even
// when ctx is already done. A failed logout is logged. All callers receive
// the first stream close result. Hooks and slot release run once.
func (s *Session) CloseContext(ctx context.Context) error {
	s.closeOnce.Do(func() { s.closeErr = s.close(ctx) })
	return s.closeErr
}

// Healthy reports whether the session is still synchronized with the
// device; an unhealthy session refuses every operation and should be
// closed.
func (s *Session) Healthy() bool { return s.t.Healthy() }

// Done is closed when the device hangs up or the session closes, so a pool
// can drop a dead session without sending anything.
func (s *Session) Done() <-chan struct{} { return s.t.Done() }

// Run sends one command and returns the answer.
func (s *Session) Run(ctx context.Context, cmd terminal.Command) (terminal.Response, error) {
	if err := s.acquireOperation(); err != nil {
		return terminal.Response{}, err
	}
	defer s.operation.Unlock()

	var r terminal.Response
	err := s.op(ctx, OpCommand, texts(cmd), !ReadOnly(s.drv, cmd.Text) || s.t.ModeConfiguring(cmd.Mode) || len(cmd.Rules) > 0 || cmd.Allow != terminal.RiskRoutine, func(ctx context.Context) error {
		var err error
		r, err = s.t.Run(ctx, cmd)
		return err
	})
	return r, err
}

// Show runs a read command and returns its body. A rejected command is an
// error coded CodeRejected.
func (s *Session) Show(ctx context.Context, command string) (string, error) {
	if err := s.acquireOperation(); err != nil {
		return "", err
	}
	defer s.operation.Unlock()

	var text string
	err := s.op(ctx, OpCommand, []string{command}, !ReadOnly(s.drv, command), func(ctx context.Context) error {
		r, err := s.t.Run(ctx, terminal.Command{Text: command})
		if err != nil {
			return err
		}
		if !r.OK() {
			return rejected("connector: show", r)
		}
		text = r.Text()
		return nil
	})
	return text, err
}

// Collect runs read commands into a capture. A rejected command is a
// failed output, not an error; a session failure stops collection and
// returns the partial capture with the error.
func (s *Session) Collect(ctx context.Context, commands []string) (capture.Capture, error) {
	if err := s.acquireOperation(); err != nil {
		return capture.Capture{}, err
	}
	defer s.operation.Unlock()

	c := capture.Capture{Host: s.dev.Mgmt, Prompt: s.t.Prompt(), Outputs: make([]capture.Output, 0, len(commands))}
	err := s.op(ctx, OpCommand, slices.Clone(commands), false, func(ctx context.Context) error {
		return s.collect(ctx, commands, &c)
	})
	return c, err
}

// Write sends one configuration command. A rejection is an error coded
// CodeRejected with the matched reason. HA members that must not be
// changed refuse writes before sending.
func (s *Session) Write(ctx context.Context, cmd change.Command) error {
	if err := s.acquireOperation(); err != nil {
		return err
	}
	defer s.operation.Unlock()

	return s.op(ctx, OpWrite, []string{cmd.Display()}, true, func(ctx context.Context) error {
		r, err := s.t.Run(ctx, terminal.Command{Text: cmd.Text, Sensitive: cmd.Sensitive})
		if err != nil {
			return err
		}
		if !r.OK() {
			return rejected("connector: write", r)
		}
		return nil
	})
}

// Config reads and cleans the running configuration.
func (s *Session) Config(ctx context.Context) (string, error) {
	text, _, err := s.ConfigCapture(ctx)
	return text, err
}

// ConfigCapture returns the driver-verified configuration and the underlying
// command responses in execution order, including partial reads on failure.
func (s *Session) ConfigCapture(ctx context.Context) (string, capture.Capture, error) {
	if err := s.acquireOperation(); err != nil {
		return "", capture.Capture{}, err
	}
	defer s.operation.Unlock()
	return s.configCapture(ctx)
}

// Save persists the running configuration and requires the platform's
// affirmative evidence. HA members that must not be changed refuse.
func (s *Session) Save(ctx context.Context) error {
	if err := s.acquireOperation(); err != nil {
		return err
	}
	defer s.operation.Unlock()
	return s.save(ctx)
}

// Commit loads body into the candidate configuration and commits it. With
// o.Confirm the commit rolls back unless ConfirmCommit confirms it in
// time; see PendingCommit.
func (s *Session) Commit(ctx context.Context, body []string, o driver.CommitOptions) (terminal.Receipt, error) {
	if err := s.acquireOperation(); err != nil {
		return terminal.Receipt{}, err
	}
	defer s.operation.Unlock()
	return s.commit(ctx, body, o)
}

// Export uploads the configuration from the device. HA and identity guards apply before any transfer.
func (s *Session) Export(ctx context.Context, e driver.Export) (terminal.Receipt, error) {
	if err := s.acquireOperation(); err != nil {
		return terminal.Receipt{}, err
	}
	defer s.operation.Unlock()

	p, err := s.exportProcedure(e)
	if err != nil {
		return terminal.Receipt{}, err
	}
	return s.runExport(ctx, p, e.File)
}

// CanCheckpoint reports whether the platform declares checkpoints.
func (s *Session) CanCheckpoint() bool {
	_, ok := driver.As[driver.Checkpointer](s.drv)
	return ok
}

// Checkpoint records the running configuration under name.
func (s *Session) Checkpoint(ctx context.Context, name string) error {
	if err := s.acquireOperation(); err != nil {
		return err
	}
	defer s.operation.Unlock()

	return s.checkpoint(ctx, OpCheckpoint, name, driver.Checkpointer.CheckpointProcedure)
}

// Rollback restores the checkpoint name.
func (s *Session) Rollback(ctx context.Context, name string) error {
	if err := s.acquireOperation(); err != nil {
		return err
	}
	defer s.operation.Unlock()

	return s.checkpoint(ctx, OpRollback, name, driver.Checkpointer.RollbackProcedure)
}

// acquireOperation admits one external operation. Nested steps run under
// their caller's ownership and still report their own hooks.
func (s *Session) acquireOperation() error {
	if !s.operation.TryLock() {
		return failure.New(failure.CodeBusy, "connector: session")
	}
	return nil
}

func (s *Session) configCapture(ctx context.Context) (string, capture.Capture, error) {
	cr, ok := driver.As[driver.ConfigReader](s.drv)
	if !ok {
		return "", capture.Capture{}, failure.New(failure.CodeUnsupported, "connector: config")
	}
	steps := cr.ConfigSteps()
	out := capture.Capture{Host: s.dev.Mgmt, Prompt: s.Prompt()}
	var text string
	err := s.op(ctx, OpConfig, texts(steps...), false, func(ctx context.Context) error {
		var err error
		text, err = s.config(ctx, cr, steps, &out)
		return err
	})
	if err != nil {
		body, scoped := cr.(interface{ ConfigBodyStep(index int) bool })
		for i := range out.Outputs {
			o := &out.Outputs[i]
			if o.OK() && (!scoped || body.ConfigBodyStep(i)) {
				o.Failure = failure.CodeIncomplete
			}
		}
	}
	return text, out, err
}

func (s *Session) save(ctx context.Context) error {
	sv, ok := driver.As[driver.Saver](s.drv)
	if !ok {
		return failure.New(failure.CodeUnsupported, "connector: save")
	}
	p := sv.SaveProcedure()
	_, err := s.opReceipt(ctx, OpSave, texts(p.Steps...), true, func(ctx context.Context) (terminal.Receipt, error) {
		return s.t.Execute(ctx, p)
	})
	return err
}

func (s *Session) commit(ctx context.Context, body []string, o driver.CommitOptions) (terminal.Receipt, error) {
	if err := s.guardWrite("connector: commit"); err != nil {
		return terminal.Receipt{}, err
	}
	cm, ok := driver.As[driver.Committer](s.drv)
	if !ok {
		return terminal.Receipt{}, failure.New(failure.CodeUnsupported, "connector: commit")
	}
	if err := s.checkCommitOptions(o); err != nil {
		return terminal.Receipt{}, err
	}
	p, err := cm.CommitProcedure(body, o)
	if err != nil {
		return terminal.Receipt{}, failure.Wrap(failure.CodeInvalid, "connector: commit", err)
	}
	return s.opReceipt(ctx, OpCommit, texts(p.Steps...), true, func(ctx context.Context) (terminal.Receipt, error) {
		rec, err := s.executeCommit(ctx, p, o)
		// Leave the candidate so the session is usable; the device
		// discards an exclusive candidate on exit.
		return rec, s.leave(ctx, err)
	})
}

func (s *Session) exportProcedure(e driver.Export) (terminal.Procedure, error) {
	if err := s.guardWrite("connector: export"); err != nil {
		return terminal.Procedure{}, err
	}
	ex, ok := driver.As[driver.Exporter](s.drv)
	if !ok {
		return terminal.Procedure{}, failure.New(failure.CodeUnsupported, "connector: export")
	}
	p, err := ex.ExportProcedure(e)
	if err != nil {
		return terminal.Procedure{}, failure.Wrap(failure.CodeInvalid, "connector: export", err)
	}
	return p, nil
}

func (s *Session) runExport(ctx context.Context, p terminal.Procedure, file string) (terminal.Receipt, error) {
	return s.opReceipt(ctx, OpExport, texts(p.Steps...), false, func(ctx context.Context) (terminal.Receipt, error) {
		rec, err := s.t.Execute(ctx, p)
		if reported := rec.Values["file"]; err == nil && file != "" && reported != "" && reported != file {
			return rec, failure.New(failure.CodeUnconfirmed, "connector: export").Because("destination_mismatch")
		}
		return rec, err
	})
}

func (s *Session) collect(ctx context.Context, commands []string, c *capture.Capture) error {
	for _, cmd := range commands {
		start, before := s.now(), s.Prompt()
		var r terminal.Response
		var err error
		if !ReadOnly(s.drv, cmd) {
			err = s.guardWrite("connector: collect")
		}
		if err == nil {
			r, err = s.t.Run(ctx, terminal.Command{Text: cmd})
		}
		o := observedOutput(cmd, before, r, start, s.now())
		if err != nil {
			o.Failure = failure.Primary(err)
			c.Outputs = append(c.Outputs, o)
			return err
		}
		if !r.OK() {
			o.Failure = failure.CodeRejected
		}
		c.Outputs = append(c.Outputs, o)
		if r.Prompt != "" {
			c.Prompt = r.Prompt
		}
	}
	return nil
}

func (s *Session) config(ctx context.Context, cr driver.ConfigReader, steps []terminal.Command, out *capture.Capture) (string, error) {
	rs := make([]terminal.Response, 0, len(steps))
	for _, step := range steps {
		started, before := s.now(), s.Prompt()
		r, err := s.t.Run(ctx, step)
		if err == nil && !r.OK() {
			err = rejected("connector: config", r)
		}
		o := observedOutput(step.Text, before, r, started, s.now())
		if err != nil {
			o.Failure = failure.Primary(err)
		}
		out.Outputs = append(out.Outputs, o)
		if err != nil {
			if s.t.Configuring() {
				// Never leave a read inside configuration mode.
				err = errors.Join(err, s.t.Leave(ctx))
			}
			return "", err
		}
		rs = append(rs, r)
	}
	text, err := cr.CleanConfig(rs)
	if err != nil {
		e := failure.Wrap(failure.CodeIncomplete, "connector: config", err)
		if errors.Is(err, driver.ErrIncomplete) {
			e = e.Because("config_truncated")
		}
		return "", e
	}
	return text, nil
}

func observedOutput(command, before string, response terminal.Response, started, finished time.Time) capture.Output {
	return capture.Output{
		Command: command, Raw: response.Raw, Prompt: response.Prompt,
		RecordedAt: finished.UTC(), Duration: finished.Sub(started),
		RecordedPrompts: &capture.Prompts{Before: before, After: response.Prompt},
	}
}

// guardWrite refuses a change before anything is sent: on an HA member
// that must not be changed, or on a device that is not the one the
// inventory names.
func (s *Session) guardWrite(op string) error {
	if !s.state.Writable {
		return failure.New(failure.CodeUnsupported, op).Because("ha_" + s.state.Role)
	}
	return s.identity
}

func (s *Session) checkpoint(ctx context.Context, kind OpKind, name string, build func(driver.Checkpointer, string) (terminal.Procedure, error)) error {
	cp, ok := driver.As[driver.Checkpointer](s.drv)
	if !ok {
		return failure.New(failure.CodeUnsupported, "connector: checkpoint")
	}
	p, err := build(cp, name)
	if err != nil {
		return failure.Wrap(failure.CodeInvalid, "connector: checkpoint", err)
	}
	_, err = s.opReceipt(ctx, kind, texts(p.Steps...), true, func(ctx context.Context) (terminal.Receipt, error) {
		return s.t.Execute(ctx, p)
	})
	return err
}

// ReadOnly reports whether the platform declares command read-only. A
// platform without a ReadOnly declaration treats every command as a
// potential write.
func ReadOnly(d driver.Driver, command string) bool {
	ro, ok := driver.As[driver.ReadOnly](d)
	return ok && ro.ReadOnly(command)
}

func rejected(op string, r terminal.Response) error {
	return failure.New(failure.CodeRejected, op).Because(string(r.Reason()))
}

func (s *Session) close(ctx context.Context) error {
	if s.release != nil {
		defer s.release()
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), logoutTimeout)
	defer cancel()
	s.tr.hooks.close(ctx, s)
	op := Operation{Kind: OpLogout, Device: s.dev.Clone(), Platform: s.drv.Platform()}
	start := s.now()
	// Closing may interrupt an in-flight operation. Only an idle session
	// can safely send a logout or change the active command's hook metadata.
	err := s.acquireOperation()
	if err == nil {
		defer s.operation.Unlock()
		s.tr.op = OpLogout
		err = s.t.Logout(ctx)
	}
	if err != nil {
		s.log.DebugContext(ctx, "connector: logout", "device", s.dev.Label(), "code", string(failure.Primary(err)), "reason", failure.Reason(err))
	}
	s.tr.hooks.after(ctx, op, outcome(err, nil, s.now().Sub(start)))
	return closeError(s.t.Close())
}

// closeError drops the errors of closing a stream the device already
// closed, such as after a logout.
func closeError(err error) error {
	if err == nil || cleanDisconnect(err) {
		return nil
	}
	return failure.Wrap(failure.CodeClosed, "connector: close", err)
}

// cleanDisconnect accepts a joined close result only when every branch is
// an ordinary disconnect. In particular a failed transcript must survive.
func cleanDisconnect(err error) bool {
	var closed bool
	for cause := err; cause != nil; cause = errors.Unwrap(cause) {
		switch e := cause.(type) { //nolint:errorlint // inspect each joined branch separately
		case interface{ Unwrap() []error }:
			causes := e.Unwrap()
			for _, child := range causes {
				if !cleanDisconnect(child) {
					return false
				}
			}
			return len(causes) > 0
		case failure.Coded:
			if e.FailureCode() != failure.CodeClosed {
				return false
			}
			closed = true
		}
	}
	return closed || errors.Is(err, io.EOF) || errors.Is(err, io.ErrClosedPipe) ||
		errors.Is(err, net.ErrClosed) || errors.Is(err, expect.ErrClosed)
}
