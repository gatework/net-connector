package connector

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gatework/net-connector/driver"
	"github.com/gatework/net-connector/terminal"
	"github.com/gatework/net-connector/transfer"
	"github.com/gatework/netops/capture"
	"github.com/gatework/netops/change"
	"github.com/gatework/netops/device"
	"github.com/gatework/netops/failure"
	"github.com/gatework/netops/ops"
)

// Session is one logged-in device session. Concurrent operations fail
// with CodeBusy. Close and state queries may run alongside an operation.
type Session struct {
	dev              device.Device
	drv              driver.Driver
	t                *terminal.Session
	life             lifecycle
	gate             admission
	state            atomic.Pointer[driver.LoginState]
	inspector        driver.PromptInspector
	now              func() time.Time
	log              *slog.Logger
	rcv              transfer.Receiver
	identityMismatch bool
	release          func()
	candidate        *Candidate // reserved across calls, owned by the admitted operation
	closeOnce        sync.Once
	closeErr         error
	// A concurrent reader can inspect the rollback deadline during a commit.
	pending atomic.Pointer[time.Time]
	// fetch pulls a device file over the session's transport, when it
	// implements transport.Fetcher.
	fetch func(ctx context.Context, path string) ([]byte, error)
}

var (
	_ ops.Session      = (*Session)(nil)
	_ ops.ConfigReader = (*Session)(nil)
)

// Device returns the device.
func (s *Session) Device() device.Device { return s.dev.Clone() }

// Driver returns the platform driver.
func (s *Session) Driver() driver.Driver { return s.drv }

// State reports the latest observed HA role. Loss of write access is sticky.
func (s *Session) State() driver.LoginState { return *s.state.Load() }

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
// when ctx is already done. All callers receive the same close result.
// A failed logout is observed separately. The slot is released once.
func (s *Session) CloseContext(ctx context.Context) error {
	s.closeOnce.Do(func() { s.closeErr = s.close(ctx) })
	return s.closeErr
}

// Healthy reports whether the session is still synchronized with the
// device; an unhealthy session refuses every operation and should be
// closed.
func (s *Session) Healthy() bool { return !s.gate.closing.Load() && s.t.Healthy() }

// Done is closed when the device hangs up or the session closes, so a pool
// can drop a dead session without sending anything.
func (s *Session) Done() <-chan struct{} { return s.t.Done() }

// Run sends one command and returns the answer.
func (s *Session) Run(ctx context.Context, cmd terminal.Command) (result terminal.Response, err error) {
	if s.instrumented() {
		cmd = cmd.Clone()
	}
	ctx, done, err := s.acquire(ctx, OpCommand, false)
	if err != nil {
		return terminal.Response{}, err
	}
	defer func() { done(err) }()

	var r terminal.Response
	err = s.op(ctx, OpCommand, []terminal.Command{cmd}, s.changesCommand(cmd), func(ctx context.Context) error {
		var err error
		r, err = s.t.Run(ctx, cmd)
		return err
	})
	return r, err
}

// Show runs a read command and returns its body. A rejected command is an
// error coded CodeRejected.
func (s *Session) Show(ctx context.Context, command string) (result string, err error) {
	ctx, done, err := s.acquire(ctx, OpCommand, false)
	if err != nil {
		return "", err
	}
	defer func() { done(err) }()

	if err := s.requireRead(command); err != nil {
		return "", err
	}
	var text string
	err = s.op(ctx, OpCommand, []terminal.Command{{Text: command}}, false, func(ctx context.Context) error {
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
// returns the partial capture with the error. All commands must be declared reads
// before any probes run.
func (s *Session) Collect(ctx context.Context, commands []string) (result capture.Capture, err error) {
	// Keep the guarded list stable through callbacks between commands.
	if s.instrumented() {
		commands = slices.Clone(commands)
	}
	ctx, done, err := s.acquire(ctx, OpCommand, false)
	if err != nil {
		return capture.Capture{}, err
	}
	defer func() { done(err) }()

	c := capture.Capture{Host: s.dev.Mgmt, Prompt: s.t.Prompt(), Outputs: make([]capture.Output, 0, len(commands))}
	for _, cmd := range commands {
		if err := s.requireRead(cmd); err != nil {
			at := s.now()
			o := observedOutput(cmd, c.Prompt, terminal.Response{}, at, at)
			o.Failure = failure.Primary(err)
			c.Outputs = append(c.Outputs, o)
			return c, err
		}
	}
	err = s.op(ctx, OpCommand, readCommands(commands), false, func(ctx context.Context) error {
		return s.collect(ctx, commands, &c)
	})
	return c, err
}

// Write sends one configuration command. A rejection is an error coded
// CodeRejected with the matched reason. HA members that must not be
// changed refuse writes before sending.
func (s *Session) Write(ctx context.Context, cmd change.Command) (err error) {
	ctx, done, err := s.acquire(ctx, OpWrite, false)
	if err != nil {
		return err
	}
	defer func() { done(err) }()

	return s.op(ctx, OpWrite, []terminal.Command{{Text: cmd.Text, Sensitive: cmd.Sensitive}}, true, func(ctx context.Context) error {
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
func (s *Session) ConfigCapture(ctx context.Context) (text string, raw capture.Capture, err error) {
	ctx, done, err := s.acquire(ctx, OpConfig, false)
	if err != nil {
		return "", capture.Capture{}, err
	}
	defer func() { done(err) }()
	return s.configCapture(ctx)
}

// Save persists the running configuration and requires the platform's
// affirmative evidence. HA members that must not be changed refuse.
func (s *Session) Save(ctx context.Context) (err error) {
	ctx, done, err := s.acquire(ctx, OpSave, false)
	if err != nil {
		return err
	}
	defer func() { done(err) }()
	return s.save(ctx)
}

// Commit loads body into the candidate configuration and commits it. With
// o.Confirm the commit rolls back unless ConfirmCommit confirms it in
// time; see PendingCommit.
func (s *Session) Commit(ctx context.Context, body []string, o driver.CommitOptions) (result terminal.Receipt, err error) {
	if s.instrumented() {
		body = slices.Clone(body)
	}
	ctx, done, err := s.acquire(ctx, OpCommit, false)
	if err != nil {
		return terminal.Receipt{}, err
	}
	defer func() { done(err) }()
	return s.commit(ctx, body, o)
}

// Export uploads the configuration from the device without changing it.
func (s *Session) Export(ctx context.Context, e driver.Export) (result terminal.Receipt, err error) {
	ctx, done, err := s.acquire(ctx, OpExport, false)
	if err != nil {
		return terminal.Receipt{}, err
	}
	defer func() { done(err) }()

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
func (s *Session) Checkpoint(ctx context.Context, name string) (err error) {
	ctx, done, err := s.acquire(ctx, OpCheckpoint, false)
	if err != nil {
		return err
	}
	defer func() { done(err) }()

	return s.checkpoint(ctx, OpCheckpoint, name, driver.Checkpointer.CheckpointProcedure)
}

// Rollback restores the checkpoint name.
func (s *Session) Rollback(ctx context.Context, name string) (err error) {
	ctx, done, err := s.acquire(ctx, OpRollback, false)
	if err != nil {
		return err
	}
	defer func() { done(err) }()

	return s.checkpoint(ctx, OpRollback, name, driver.Checkpointer.RollbackProcedure)
}

func (s *Session) configCapture(ctx context.Context) (string, capture.Capture, error) {
	cr, ok := driver.As[driver.ConfigReader](s.drv)
	if !ok {
		return "", capture.Capture{}, failure.New(failure.CodeUnsupported, "connector: config")
	}
	steps := cr.ConfigSteps()
	out := capture.Capture{Host: s.dev.Mgmt, Prompt: s.Prompt()}
	var text string
	err := s.op(ctx, OpConfig, steps, false, func(ctx context.Context) error {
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
	_, err := s.opReceipt(ctx, OpSave, p.Steps, true, func(ctx context.Context) (terminal.Receipt, error) {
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
	return s.runCommit(ctx, p, o)
}

func (s *Session) runCommit(ctx context.Context, p terminal.Procedure, o driver.CommitOptions) (terminal.Receipt, error) {
	return s.opReceipt(ctx, OpCommit, p.Steps, true, func(ctx context.Context) (terminal.Receipt, error) {
		rec, err := s.executeCommit(ctx, p, o)
		// Leave the candidate so the session is usable; the device
		// discards an exclusive candidate on exit.
		return rec, s.leave(ctx, err)
	})
}

func (s *Session) exportProcedure(e driver.Export) (terminal.Procedure, error) {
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
	return s.opReceipt(ctx, OpExport, p.Steps, false, func(ctx context.Context) (terminal.Receipt, error) {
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
		r, err := s.t.Run(ctx, terminal.Command{Text: cmd})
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
				err = errors.Join(err, s.restore(ctx))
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

func (s *Session) checkpoint(ctx context.Context, kind OpKind, name string, build func(driver.Checkpointer, string) (terminal.Procedure, error)) error {
	cp, ok := driver.As[driver.Checkpointer](s.drv)
	if !ok {
		return failure.New(failure.CodeUnsupported, "connector: checkpoint")
	}
	p, err := build(cp, name)
	if err != nil {
		return failure.Wrap(failure.CodeInvalid, "connector: checkpoint", err)
	}
	_, err = s.opReceipt(ctx, kind, p.Steps, true, func(ctx context.Context) (terminal.Receipt, error) {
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

// closeError classifies the session failure after the transport has
// filtered ordinary disconnects. A recorder can also return EOF.
func closeError(err error) error {
	if err == nil {
		return nil
	}
	return failure.Wrap(failure.CodeClosed, "connector: close", err)
}
