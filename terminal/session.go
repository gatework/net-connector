package terminal

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net"
	"net/netip"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/text/encoding"

	"github.com/gatework/expect"
	"github.com/gatework/net-connector/internal/extension"
	"github.com/gatework/netops/v2/failure"
	"github.com/gatework/netops/v2/secret"
)

// Credentials are what a login may send.
type Credentials struct {
	Username string
	Password secret.Secret
	Enable   secret.Secret
	// PasswordUsed is true when this target already used the login password during transport authentication.
	PasswordUsed bool
}

// DefaultMaxOutput bounds one dialogue when no smaller output limit is set.
const DefaultMaxOutput = 64 << 20

// Options configure a Session.
type Options struct {
	// CommandSent is invoked only after a business command has actually been
	// written, before waiting for the reply. The returned callback, if any,
	// runs when the exchange ends. Neither callback receives device content.
	CommandSent func() func()
	// Timeout is the default bound of one command; zero means 2 minutes.
	Timeout time.Duration
	// MaxOutput bounds input and retained UTF-8 response bytes per dialogue,
	// including the rendered query prompt. Zero selects 64 MiB.
	MaxOutput int
	// BudgetHost identifies the device for a request budget in ctx.
	BudgetHost netip.Addr
	// Logger receives lifecycle events without stream lengths or device output.
	Logger *slog.Logger
	// Recorder receives redacted traffic when provided. A nil factory
	// disables recording.
	Recorder Recorder
	// Label names the device in transcripts only.
	Label string
	// Now is the clock; nil uses time.Now.
	Now func() time.Time
	// Observe receives synchronous metadata. Callbacks must return promptly.
	Observe func(context.Context, Event)
	// PromptChanged runs after a prompt is pinned and all state locks are released.
	PromptChanged func(context.Context)
	// Recheck is a state-only guard after asynchronous prompt updates.
	// It must not invoke business policies again.
	Recheck func(context.Context) error
	// AllowWrite is checked on every physical write, including replies.
	AllowWrite func() bool
	// PromptSettle is how long input must stay quiet after a prompt matched
	// before the prompt counts (expect Case.Settle), so a prompt-like string
	// in output cut at a read boundary does not end a command early. Zero
	// means 50 ms; a negative value disables it.
	PromptSettle time.Duration
	// Charset declares a device that speaks GB18030, GBK or Big5 instead
	// of UTF-8 (golang.org/x/text/encoding). Input is decoded before it is
	// matched and recorded, and commands are encoded; nil means the
	// response encoding is detected afterwards.
	Charset encoding.Encoding
	// Guard may reject a business command before its initial write.
	// Credential prompts, navigation, cleanup and answers are internal.
	Guard func(context.Context, CommandCheck) error
	// ValidateCommand applies trusted built-in constraints to each expanded
	// script command before navigation. Unlike Guard it receives unmasked
	// text and must not forward it to policies, errors or telemetry.
	ValidateCommand func(context.Context, Command) error
}

// Session is a CLI conversation over one stream. Only one operation may
// run at a time. Concurrent operations fail with CodeBusy. Close and
// read-only state queries may run alongside an operation.
type Session struct {
	// Only the operation owner can send. expect delivers OpSend synchronously.
	awaitingSend bool
	initialWrite WriteReceipt
	commandDone  func()
	x            *expect.Session
	close        func() error
	c            *compiled
	o            Options
	creds        Credentials
	recording    *recordingGate
	redactor     secret.Redactor
	secrets      []secret.Secret
	// The operation owner accounts for each login credential across
	// the transport, in-band login and password-protected mode edges.
	offered [SecretPassword + 1]bool
	busy    atomic.Bool
	prompts []modePrompt
	pinned  []expect.Case
	// The operation owner is the only writer. Readers outside the
	// operation (including close hooks) take stateMu for a snapshot.
	stateMu sync.RWMutex
	host    string
	mode    Mode
	prompt  string
	banner  string
	// broken is set when the session lost track of the device: a timeout,
	// a closed stream, or an abort that found no prompt. Every later call
	// fails at once instead of reading stale output or answering a
	// question it never saw.
	broken atomic.Bool
	// question identifies a ScriptStep.Until awaiting its answer.
	question Reason
	// scriptStep is the one-based script position held by the active operation.
	scriptStep int
	// The operation owner records an observer exit before unwinding.
	interrupted bool
}

type modePrompt struct {
	mode Mode
	re   *regexp.Regexp
}

// New takes ownership of stream on success. It validates the grammar and
// configures redaction before the expect reader can consume device output.
func New(stream io.ReadWriteCloser, g Grammar, creds Credentials, o Options) (*Session, error) {
	if extension.Nil(stream) {
		return nil, failure.New(failure.CodeInternal, "terminal: session").Because(string(ReasonNilStream))
	}
	c, err := g.Clone().compile()
	if err != nil {
		return nil, failure.Wrap(failure.CodeInvalid, "terminal: grammar", err)
	}
	if o.Timeout < 0 || o.MaxOutput < 0 {
		return nil, failure.New(failure.CodeInvalid, "terminal: negative session limit")
	}
	if o.Timeout == 0 {
		o.Timeout = 2 * time.Minute
	}
	if o.MaxOutput == 0 {
		o.MaxOutput = DefaultMaxOutput
	}
	if o.Logger == nil {
		o.Logger = slog.New(slog.DiscardHandler)
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	switch {
	case o.PromptSettle == 0:
		o.PromptSettle = 50 * time.Millisecond
	case o.PromptSettle < 0:
		o.PromptSettle = 0
	}
	s := &Session{c: c, o: o, creds: creds}
	s.offered[SecretPassword] = creds.PasswordUsed
	s.remember(creds.Password)
	s.remember(creds.Enable)
	if err := s.pin(""); err != nil {
		return nil, err
	}
	if err := s.start(stream); err != nil {
		return nil, err
	}
	return s, nil
}

// sessionStream enforces the write guard and filters ordinary disconnects.
type sessionStream struct {
	io.ReadWriteCloser
	allowWrite func() bool
}

func (s *sessionStream) Write(p []byte) (int, error) {
	if s.allowWrite != nil && !s.allowWrite() {
		return 0, io.ErrClosedPipe
	}
	return s.ReadWriteCloser.Write(p)
}

func (s *sessionStream) Close() error {
	// Filter only transport failures, before expect joins them with
	// transcript failures that may carry the same disconnect errors.
	err := s.ReadWriteCloser.Close()
	if cleanDisconnect(err) {
		return nil
	}
	return err
}

// cleanDisconnect accepts a joined transport error only when every
// branch is an ordinary disconnect, such as a hangup after logout.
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

func (s *sessionStream) SetWriteDeadline(t time.Time) error {
	if stream, ok := s.ReadWriteCloser.(interface {
		SetWriteDeadline(deadline time.Time) error
	}); ok {
		return stream.SetWriteDeadline(t)
	}
	return errors.ErrUnsupported
}

// Close ends the session and closes the stream and any recording once.
// Call Logout first to end the remote login.
func (s *Session) Close() error { return s.close() }

// logoutWait bounds how long Logout waits for the device to hang up.
const logoutWait = 3 * time.Second

// Logout leaves configuration mode, discarding an uncommitted exclusive
// candidate through the grammar's rules, and sends the grammar's Logout
// command, waiting briefly for the device to close the stream. It is best
// effort: a device that stays connected is not an error, and Close must
// still be called. A broken session is not logged out.
func (s *Session) Logout(ctx context.Context) error {
	release, err := s.acquire()
	if err != nil {
		return err
	}
	defer release()
	if err := s.enter(ctx, modeOperational); err != nil {
		return err
	}
	if s.c.g.Logout == "" {
		return nil
	}
	if _, err := s.x.SendLine(ctx, s.c.g.Logout); err != nil {
		return s.fail("terminal: logout", err)
	}
	cases := append(s.promptCases(), expect.Case{Pattern: expect.EOF()})
	_, err = s.x.Expect(ctx, cases, expect.WithTimeout(logoutWait))
	// Whatever happened, the conversation is over.
	s.broken.Store(true)
	if err != nil && !errors.Is(err, expect.ErrTimeout) && !errors.Is(err, expect.ErrClosed) && !errors.Is(err, io.EOF) {
		return classify("terminal: logout", err)
	}
	return nil
}

// Host returns the hostname learned from the prompt.
func (s *Session) Host() string {
	s.stateMu.RLock()
	defer s.stateMu.RUnlock()
	return s.host
}

// Mode returns the current mode.
func (s *Session) Mode() Mode {
	s.stateMu.RLock()
	defer s.stateMu.RUnlock()
	return s.mode
}

// Configuring reports whether the session is in a configuration mode.
func (s *Session) Configuring() bool { return s.c.graph.configuring(s.Mode()) }

// ModeConfiguring reports whether m is a configuration mode of the
// session's grammar.
func (s *Session) ModeConfiguring(m Mode) bool { return s.c.graph.configuring(m) }

// Leave moves the session out of configuration mode, to whichever
// operational mode the device returns to.
func (s *Session) Leave(ctx context.Context) error {
	release, err := s.acquire()
	if err != nil {
		return err
	}
	defer release()
	return s.enter(ctx, modeOperational)
}

// Prompt returns the last prompt.
func (s *Session) Prompt() string {
	s.stateMu.RLock()
	defer s.stateMu.RUnlock()
	return s.prompt
}

// Banner returns the text before the first prompt with registered credentials masked.
func (s *Session) Banner() string {
	s.stateMu.RLock()
	defer s.stateMu.RUnlock()
	return s.banner
}

// LineWidth returns the terminal width the grammar asks for.
func (g Grammar) LineWidth() int {
	if g.Width > 0 {
		return g.Width
	}
	return 511
}

// Enter moves the session to mode m.
func (s *Session) Enter(ctx context.Context, m Mode) error {
	release, err := s.acquire()
	if err != nil {
		return err
	}
	defer release()
	return s.enter(ctx, m)
}

// ValidateCommand checks syntax and all declared modes against the
// session's immutable graph without navigating or sending any bytes.
// Runtime checks still verify the current prompt and actual landing.
func (s *Session) ValidateCommand(cmd Command) error {
	if err := cmd.Validate(); err != nil {
		return failure.Wrap(failure.CodeInvalid, "terminal: command", err)
	}
	if cmd.Mode == ModeAny && cmd.RequireMode == ModeAny && cmd.ExpectMode == ModeAny {
		return nil
	}
	return s.c.graph.validateModes(cmd)
}

// Run sends cmd in its mode and returns the device's answer. A command the
// device rejects returns a Rejected response and a nil error; the error is
// for failures that leave the session unusable or the outcome unknown.
func (s *Session) Run(ctx context.Context, cmd Command) (Response, error) {
	cmd, err := cmd.compile()
	if err != nil {
		return Response{}, failure.Wrap(failure.CodeInvalid, "terminal: command", err)
	}
	release, err := s.acquire()
	if err != nil {
		return Response{}, err
	}
	defer release()
	if err := s.c.graph.validateModes(cmd); err != nil {
		return Response{}, err
	}
	if err := s.protectReplies(cmd.Rules); err != nil {
		return Response{}, err
	}
	r, err := s.run(ctx, cmd)
	if err == nil && r.OK() {
		err = s.checkMode(cmd.ExpectMode)
	}
	return r.Response, err
}

// String identifies the session without device data.
func (s *Session) String() string { return fmt.Sprintf("terminal.Session(%s)", s.Mode()) }

// Healthy reports whether the session is still synchronized with the
// device. After a timeout, a closed stream or an abort that did not find
// the prompt again, every call fails with CodeClosed and reason
// "desynced"; the caller should close the session.
func (s *Session) Healthy() bool { return !s.broken.Load() && s.x.Err() == nil }

// Done is closed when the device side of the session ends: the stream
// closed or failed, or the session was closed. A pool can select on it to
// drop a dead session without sending anything.
func (s *Session) Done() <-chan struct{} { return s.x.Done() }

func (s *Session) start(stream io.ReadWriteCloser) error {
	ending := s.c.g.LineEnding
	if ending == "" {
		ending = "\n"
	}
	var secrets []string
	for _, value := range []secret.Secret{s.creds.Password, s.creds.Enable} {
		if !value.Empty() {
			secrets = append(secrets, value.Reveal())
		}
	}
	// Leave room for prompts and pager markers excluded from the output.
	const overhead = 64 << 10
	bufferLimit := min(s.o.MaxOutput, math.MaxInt-overhead) + overhead
	opts := []expect.SessionOption{
		expect.WithLineEnding(ending), expect.WithBufferLimit(bufferLimit), expect.WithRemoveNulls(true),
		expect.WithLogger(slog.New(streamLog{s.o.Logger.Handler()})), expect.WithLabel(s.o.Label),
		expect.WithRedaction(secrets, s.c.redact...),
		// Prompts, pagers and questions are matched on the text a screen
		// shows. The tap can still see redacted terminal control sequences.
		expect.WithTerminalFilter(),
	}
	if s.o.CommandSent != nil || s.o.Observe != nil {
		opts = append(opts, expect.WithObserver(s.trackSend))
	}
	if s.o.Charset != nil {
		opts = append(opts, expect.WithCharset(s.o.Charset))
	}
	var rec Recording
	if open := s.o.Recorder; open != nil {
		s.o.Recorder = nil
		var err error
		rec, err = openRecording(open, s.o.Label)
		if err != nil {
			return err
		}
		s.recording = &recordingGate{dst: rec}
		opts = append(opts, expect.WithTap(s.recording))
	}
	input := &sessionStream{ReadWriteCloser: stream, allowWrite: s.o.AllowWrite}
	x, err := expect.NewSession(input, opts...)
	if err != nil {
		return errors.Join(failure.Wrap(failure.CodeInternal, "terminal: session", err), closeRecording(rec))
	}
	s.x = x
	s.close = x.Close
	if rec != nil {
		s.close = sync.OnceValue(func() error {
			// Close delivers the last redacted bytes to the recording.
			return errors.Join(x.Close(), closeRecording(rec))
		})
	}
	return nil
}

// pin compiles the prompts for host ("" means any hostname).
func (s *Session) pin(host string) error {
	ps := make([]modePrompt, len(s.c.g.Prompts))
	cases := make([]expect.Case, len(ps))
	for i, p := range s.c.g.Prompts {
		re, err := p.compile(host)
		if err != nil {
			return failure.Wrap(failure.CodeInvalid, "terminal: prompt", err)
		}
		ps[i] = modePrompt{mode: p.Mode, re: regexp.MustCompile(p.expression(host))}
		cases[i] = expect.Case{Pattern: re, Omit: true, Settle: s.o.PromptSettle}
	}
	s.prompts, s.pinned, s.host = ps, cases, host
	return nil
}

func (s *Session) acquire() (func(), error) {
	if !s.busy.CompareAndSwap(false, true) {
		return nil, failure.New(failure.CodeBusy, "terminal")
	}
	if s.broken.Load() {
		s.busy.Store(false)
		return nil, failure.New(failure.CodeClosed, "terminal").Because(string(ReasonDesynced))
	}
	if err := s.x.Err(); err != nil {
		// The device hung up: fail before sending anything.
		s.busy.Store(false)
		return nil, failure.Wrap(failure.CodeClosed, "terminal", err).Because(string(ReasonDesynced))
	}
	return func() { s.busy.Store(false) }, nil
}

// The cases are read-only until the next pin. Appending login or mode
// handlers must always allocate a separate slice.
func (s *Session) promptCases() []expect.Case {
	return slices.Clip(s.pinned)
}

// arrive records the prompt a prompt case matched and learns the host.
func (s *Session) arrive(ctx context.Context, r expect.Result) error {
	before := s.mode
	if err := s.recordPrompt(r); err != nil {
		return err
	}
	if s.o.PromptChanged != nil {
		s.notifyPrompt(ctx)
	}
	if before != s.mode {
		s.emit(ctx, Event{Kind: ModeChanged, From: before, To: s.mode})
	}
	return nil
}

// A role observer can exit during navigation or recovery, even when no
// command observer is installed. Never continue a half-processed prompt.
func (s *Session) notifyPrompt(ctx context.Context) {
	returned := false
	defer func() {
		if !returned {
			s.interrupt()
		}
	}()
	s.o.PromptChanged(ctx)
	returned = true
}

func (s *Session) recordPrompt(r expect.Result) error {
	if r.CaseIndex < 0 || r.CaseIndex >= len(s.prompts) {
		return failure.New(failure.CodeProtocol, "terminal: prompt")
	}
	mode, ok := s.classify(r.CaseIndex, r.Match)
	if !ok {
		return failure.New(failure.CodeProtocol, "terminal: prompt").Because("excluded_prompt")
	}
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	s.mode, s.prompt = mode, strings.TrimSpace(strings.Trim(r.Match, "\r\n\x00"))
	if s.host != "" {
		return nil
	}
	for _, c := range r.Captures {
		if c.Name == "host" && c.Matched && c.Text != "" {
			return s.pin(c.Text)
		}
	}
	return nil
}
