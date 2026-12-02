package connector

import (
	"context"
	"slices"
	"time"

	"github.com/gatework/net-connector/terminal"
	"github.com/gatework/netops/device"
	"github.com/gatework/netops/failure"
	"github.com/gatework/netops/secret"
)

// OpKind names a session operation in hooks.
type OpKind string

// Operations a hook sees.
const (
	OpLogin      OpKind = "login"
	OpDetect     OpKind = "detect"
	OpCommand    OpKind = "command" // Run, Show, Collect
	OpConfig     OpKind = "config"  // reading the running configuration
	OpWrite      OpKind = "write"
	OpApply      OpKind = "apply"
	OpSave       OpKind = "save"
	OpCommit     OpKind = "commit"
	OpCheckpoint OpKind = "checkpoint"
	OpRollback   OpKind = "rollback"
	OpExport     OpKind = "export"
	OpBackup     OpKind = "backup"
	OpScript     OpKind = "script"
	OpLogout     OpKind = "logout"
)

// Operation is what a hook knows about an operation before it runs.
// Sensitive commands are masked.
type Operation struct {
	Kind     OpKind
	Device   device.Device
	Platform string
	Commands []string
}

// Outcome is how an operation ended.
type Outcome struct {
	Err      error
	Code     failure.Code
	Reason   string
	Duration time.Duration
	// Receipt is the evidence of a procedure (save, commit, export...).
	Receipt *terminal.Receipt
}

// CommandInfo is what a hook knows about one command before it is sent.
type CommandInfo struct {
	// Text is the command, masked when Sensitive.
	Text      string
	Sensitive bool
	Mode      terminal.Mode
	// Op is the operation that sends the command.
	Op OpKind
}

// Hooks observe and may veto a session's lifecycle, in the spirit of
// net/http/httptrace.ClientTrace: every field is optional. Hooks can stop
// an operation but cannot change what is sent or what the device answered,
// so receipts and audit trails stay trustworthy. Built-in guards (HA role,
// identity) run first and cannot be bypassed.
//
// Hooks may be called from several sessions at once and must be safe for
// concurrent use.
type Hooks struct {
	// OnOpen runs after login, the platform's login inspection and the
	// identity check. An error closes the session and fails the Dial.
	OnOpen func(ctx context.Context, s *Session) error
	// OnClose runs before the session logs out.
	OnClose func(ctx context.Context, s *Session)
	// Before runs before an operation; an error vetoes it and nothing is
	// sent. Logout cannot be vetoed.
	Before func(ctx context.Context, op Operation) error
	// After runs after every operation, including vetoed and failed ones.
	After func(ctx context.Context, op Operation, out Outcome)
	// BeforeCommand runs before each command line is sent: preparation,
	// mode changes, procedure and script steps, every Apply line. An error
	// vetoes the command; the session stays usable. Credentials, pager
	// keys and answers to questions are not commands.
	BeforeCommand func(ctx context.Context, dev device.Device, cmd CommandInfo) error
	// AfterCommand reports completed responses and unanswered transport writes.
	AfterCommand func(ctx context.Context, dev device.Device, ev terminal.Event)
}

// Observer receives command events, for metrics and audit trails.
type Observer interface {
	Observe(dev device.Device, ev terminal.Event)
}

// ObserverHooks adapts an Observer to Hooks.AfterCommand.
func ObserverHooks(o Observer) Hooks {
	return Hooks{AfterCommand: func(_ context.Context, dev device.Device, ev terminal.Event) { o.Observe(dev, ev) }}
}

// chain runs hooks in order; After hooks run in reverse, like defers.
type chain []Hooks

func (c chain) before(ctx context.Context, op Operation) error {
	for _, h := range c {
		if h.Before == nil {
			continue
		}
		if err := h.Before(ctx, op); err != nil {
			return vetoed(err)
		}
	}
	return nil
}

func (c chain) after(ctx context.Context, op Operation, out Outcome) {
	for _, h := range slices.Backward(c) {
		if h.After != nil {
			h.After(ctx, op, out)
		}
	}
}

func (c chain) open(ctx context.Context, s *Session) error {
	for _, h := range c {
		if h.OnOpen == nil {
			continue
		}
		if err := h.OnOpen(ctx, s); err != nil {
			return vetoed(err)
		}
	}
	return nil
}

func (c chain) close(ctx context.Context, s *Session) {
	for _, h := range slices.Backward(c) {
		if h.OnClose != nil {
			h.OnClose(ctx, s)
		}
	}
}

// vetoed keeps a hook's coded error; an uncoded one becomes invalid_input
// with reason "vetoed". The hook's error stays in the chain for errors.Is.
func vetoed(err error) error {
	if failure.Primary(err) != failure.CodeUnset && failure.Primary(err) != failure.CodeInternal {
		return err
	}
	return failure.Wrap(failure.CodeInvalid, "connector: hook", err).Because("vetoed")
}

// tracker tells the command hooks which operation is running. The
// terminal session's guard and observer read it; one session runs one
// operation at a time.
type tracker struct {
	dev   device.Device
	hooks chain
	op    OpKind
}

// guard is the terminal command guard of a session.
func (tr *tracker) guard(ctx context.Context, cmd terminal.Command) error {
	info := CommandInfo{Text: cmd.Text, Sensitive: cmd.Sensitive, Mode: cmd.Mode, Op: tr.op}
	if cmd.Sensitive {
		info.Text = secret.Mask
	}
	for _, h := range tr.hooks {
		if h.BeforeCommand == nil {
			continue
		}
		if err := h.BeforeCommand(ctx, tr.dev, info); err != nil {
			return vetoed(err)
		}
	}
	return nil
}

// observe is the terminal observer of a session.
func (tr *tracker) observe(ev terminal.Event) {
	for _, h := range tr.hooks {
		if h.AfterCommand != nil {
			h.AfterCommand(context.Background(), tr.dev, ev)
		}
	}
}

// terminalHooks returns the terminal options that feed tr, nil when no
// hook needs them.
func (tr *tracker) terminalHooks() (func(context.Context, terminal.Command) error, func(terminal.Event)) {
	var guard func(context.Context, terminal.Command) error
	var observe func(terminal.Event)
	if slices.ContainsFunc(tr.hooks, func(h Hooks) bool { return h.BeforeCommand != nil }) {
		guard = tr.guard
	}
	if slices.ContainsFunc(tr.hooks, func(h Hooks) bool { return h.AfterCommand != nil }) {
		observe = tr.observe
	}
	return guard, observe
}

// op runs fn as one operation: the built-in write guard when write is
// set, the Before hooks, fn, then the After hooks with the outcome.
func (s *Session) op(ctx context.Context, kind OpKind, commands []string, write bool, fn func(context.Context) error) error {
	return s.perform(ctx, kind, commands, write, func(ctx context.Context) (*terminal.Receipt, error) { return nil, fn(ctx) })
}

// opReceipt is op for a procedure whose receipt the After hooks see.
func (s *Session) opReceipt(ctx context.Context, kind OpKind, commands []string, write bool, fn func(context.Context) (terminal.Receipt, error)) (terminal.Receipt, error) {
	var rec terminal.Receipt
	err := s.perform(ctx, kind, commands, write, func(ctx context.Context) (*terminal.Receipt, error) {
		var err error
		rec, err = fn(ctx)
		return &rec, err
	})
	return rec, err
}

func (s *Session) perform(ctx context.Context, kind OpKind, commands []string, write bool, fn func(context.Context) (*terminal.Receipt, error)) error {
	operation := Operation{Kind: kind, Device: s.dev.Clone(), Platform: s.drv.Platform(), Commands: commands}
	start := s.now()
	var rec *terminal.Receipt
	var err error
	if write {
		err = s.guardWrite("connector: " + string(kind))
	}
	if err == nil {
		err = s.tr.hooks.before(ctx, operation)
	}
	if err == nil {
		prev := s.tr.op
		s.tr.op = kind
		rec, err = fn(ctx)
		s.tr.op = prev
	}
	s.tr.hooks.after(ctx, operation, outcome(err, rec, s.now().Sub(start)))
	return err
}

func outcome(err error, rec *terminal.Receipt, d time.Duration) Outcome {
	out := Outcome{Err: err, Duration: d, Receipt: rec}
	if err != nil {
		out.Code, out.Reason = failure.Primary(err), failure.Reason(err)
	}
	return out
}

// texts masks sensitive terminal commands for an Operation.
func texts(cmds ...terminal.Command) []string {
	out := make([]string, len(cmds))
	for i, c := range cmds {
		out[i] = c.Text
		if c.Sensitive {
			out[i] = secret.Mask
		}
	}
	return out
}
