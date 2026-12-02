package terminal

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"golang.org/x/text/encoding"

	"github.com/gatework/expect"
	"github.com/gatework/expect/record"
	"github.com/gatework/netops/failure"
	"github.com/gatework/netops/secret"
)

// Credentials are what a login may send.
type Credentials struct {
	Username string
	Password secret.Secret
	Enable   secret.Secret
}

// Options configure a Session.
type Options struct {
	// Timeout is the default bound of one command; zero means 2 minutes.
	Timeout time.Duration
	// MaxOutput bounds one response in bytes; zero means 64 MiB.
	MaxOutput int
	// Logger receives lifecycle events, never device output.
	Logger *slog.Logger
	// Recorder keeps the session transcript; nil records with the
	// EXPECT_RECORD_* environment defaults (on, under ~/.local/share/gatework/expect), and
	// record.Disabled() records nothing.
	Recorder *record.Recorder
	// Label names the device in transcripts and log attributes.
	Label string
	// Now is the clock; nil uses time.Now.
	Now func() time.Time
	// Observe, when set, receives an Event after every command, including
	// preparation, mode changes and procedure steps. It must not block.
	Observe func(Event)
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
	// Guard, when set, runs before every command line is sent, including
	// preparation, mode changes, privilege escalation and procedure and
	// script steps. An error vetoes the command: nothing is sent and the
	// session stays usable. Credentials, pager keys, answers to questions
	// and the logout command are not commands.
	Guard func(ctx context.Context, cmd Command) error
}

// Event describes one finished command for metrics and audit. It carries
// no device output; a sensitive command is masked.
type Event struct {
	WriteReceipt
	Command  string        `json:"command"`
	Mode     Mode          `json:"mode"`
	Verdict  Verdict       `json:"verdict"`
	Reason   Reason        `json:"reason,omitempty"`
	Answered []string      `json:"answered,omitempty"`
	Bytes    int           `json:"bytes"`
	Duration time.Duration `json:"duration"`
	// Failure is the session failure code, when the command failed.
	Failure failure.Code `json:"failure,omitempty"`
}

// Session is a CLI conversation over one stream. It is not safe for
// concurrent use: a call made while another runs fails with CodeBusy.
type Session struct {
	x       *expect.Session
	c       *compiled
	o       Options
	creds   Credentials
	busy    atomic.Bool
	prompts []modePrompt
	host    string
	mode    Mode
	prompt  string
	banner  string
	// broken is set when the session lost track of the device: a timeout,
	// a closed stream, or an abort that found no prompt. Every later call
	// fails at once instead of reading stale output or answering a
	// question it never saw.
	broken bool
	// talking is set while a script dialogue left the device at a
	// question rather than a prompt (ScriptStep.Until).
	talking bool
}

type modePrompt struct {
	mode    Mode
	matcher expect.Pattern
	re      *regexp.Regexp
}

// New takes ownership of stream on success. It validates the grammar and
// configures redaction before the expect reader can consume device output.
func New(stream io.ReadWriteCloser, g Grammar, creds Credentials, o Options) (*Session, error) {
	c, err := g.compile()
	if err != nil {
		return nil, failure.Wrap(failure.CodeInvalid, "terminal: grammar", err)
	}
	if o.Timeout <= 0 {
		o.Timeout = 2 * time.Minute
	}
	if o.MaxOutput <= 0 {
		o.MaxOutput = 64 << 20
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
	ending := g.LineEnding
	if ending == "" {
		ending = "\n"
	}
	opts := []expect.SessionOption{
		expect.WithLineEnding(ending), expect.WithBufferLimit(o.MaxOutput + (64 << 10)), expect.WithRemoveNulls(true),
		expect.WithLogger(o.Logger), expect.WithLabel(o.Label), expect.WithWindow(g.LineWidth(), 24),
		// Prompts, pagers and questions are matched on the text a screen
		// shows, not on colors and cursor commands; transcripts stay raw.
		expect.WithTerminalFilter(),
	}
	if o.Charset != nil {
		opts = append(opts, expect.WithCharset(o.Charset))
	}
	if o.Recorder != nil {
		opts = append(opts, expect.WithRecorder(o.Recorder))
	}
	s := &Session{c: c, o: o, creds: creds}
	if err := s.pin(""); err != nil {
		return nil, err
	}
	if nilStream(stream) {
		return nil, failure.New(failure.CodeInternal, "terminal: nil stream")
	}
	input := &sessionStream{ReadWriteCloser: stream, ready: make(chan struct{})}
	x, err := expect.NewSession(input, opts...)
	if err != nil {
		return nil, failure.Wrap(failure.CodeInternal, "terminal: session", err)
	}
	err = registerRedaction(x, c.redact, creds)
	input.active = err == nil
	close(input.ready)
	if err != nil {
		return nil, errors.Join(failure.Wrap(failure.CodeInternal, "terminal: redact", err), x.Close())
	}
	s.x = x
	return s, nil
}

func registerRedaction(x *expect.Session, patterns []*regexp.Regexp, creds Credentials) error {
	for _, re := range patterns {
		if err := x.RedactPattern(re); err != nil {
			return err
		}
	}
	var secrets []string
	for _, v := range []string{creds.Password.Reveal(), creds.Enable.Reveal()} {
		if v != "" {
			secrets = append(secrets, v)
		}
	}
	if len(secrets) > 0 {
		return x.Redact(secrets...)
	}
	return nil
}

// sessionStream keeps read-ahead behind redaction setup. When setup fails,
// closing expect releases its pump without closing the caller's stream.
type sessionStream struct {
	io.ReadWriteCloser
	ready  chan struct{}
	active bool
}

func (s *sessionStream) Read(p []byte) (int, error) {
	<-s.ready
	if !s.active {
		return 0, io.ErrClosedPipe
	}
	return s.ReadWriteCloser.Read(p)
}

func (s *sessionStream) Close() error {
	if !s.active {
		return nil
	}
	return s.ReadWriteCloser.Close()
}

func (s *sessionStream) SetWriteDeadline(t time.Time) error {
	if stream, ok := s.ReadWriteCloser.(interface {
		SetWriteDeadline(deadline time.Time) error
	}); ok {
		return stream.SetWriteDeadline(t)
	}
	return errors.ErrUnsupported
}

func nilStream(stream io.ReadWriteCloser) bool {
	v := reflect.ValueOf(stream)
	switch v.Kind() { //nolint:exhaustive // only nil-capable stream types are relevant
	case reflect.Invalid:
		return true
	case reflect.Chan, reflect.Func, reflect.Map, reflect.Pointer, reflect.Slice:
		return v.IsNil()
	default:
		return false
	}
}

// Close ends the session and closes the stream. It does not log out; see
// Logout.
func (s *Session) Close() error { return s.x.Close() }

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
	s.broken = true
	if err != nil && !errors.Is(err, expect.ErrTimeout) && !errors.Is(err, expect.ErrClosed) && !errors.Is(err, io.EOF) {
		return classify("terminal: logout", err)
	}
	return nil
}

// Host returns the hostname learned from the prompt.
func (s *Session) Host() string { return s.host }

// Mode returns the current mode.
func (s *Session) Mode() Mode { return s.mode }

// Configuring reports whether the session is in a configuration mode.
func (s *Session) Configuring() bool { return s.c.graph.configuring(s.mode) }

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
func (s *Session) Prompt() string { return s.prompt }

// Banner returns the text received before the first prompt.
func (s *Session) Banner() string { return s.banner }

// LineWidth returns the terminal width the grammar asks for.
func (g Grammar) LineWidth() int {
	if g.Width > 0 {
		return g.Width
	}
	return 511
}

// stopError ends an Expect loop from a handler; err says why.
type stopError struct{ err error }

func (e *stopError) Error() string { return e.err.Error() }
func (e *stopError) Unwrap() error { return e.err }

func stop(code failure.Code, reason Reason) (expect.Action, error) {
	return expect.Return, &stopError{failure.New(code, "terminal").Because(string(reason))}
}

// Login authenticates, learns the hostname, escalates privilege when the
// grammar needs it and runs the preparation commands.
func (s *Session) Login(ctx context.Context) error {
	release, err := s.acquire()
	if err != nil {
		return err
	}
	defer release()
	if err := s.login(ctx); err != nil {
		return err
	}
	if err := s.enter(ctx, s.c.graph.dflt); err != nil {
		return err
	}
	for _, text := range s.c.g.Preparation {
		r, err := s.run(ctx, Command{Text: text})
		if err != nil {
			return err
		}
		if !r.OK() {
			return failure.New(failure.CodeRejected, "terminal: prepare").Because(string(r.Reason()))
		}
	}
	return nil
}

// within counts an answer of rl and reports whether its limit allows it.
func within(rl Rule, answered map[string]int) bool {
	answered[rl.Name]++
	limit := rl.Limit
	if limit == 0 {
		limit = 1
	}
	return limit < 0 || answered[rl.Name] <= limit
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

// Run sends cmd in its mode and returns the device's answer. A command the
// device rejects returns a Rejected response and a nil error; the error is
// for failures that leave the session unusable or the outcome unknown.
func (s *Session) Run(ctx context.Context, cmd Command) (Response, error) {
	if err := cmd.Validate(); err != nil {
		return Response{}, failure.Wrap(failure.CodeInvalid, "terminal: command", err)
	}
	rules, err := compileRules(cmd.Rules)
	if err != nil {
		return Response{}, failure.Wrap(failure.CodeInvalid, "terminal: command", err)
	}
	release, err := s.acquire()
	if err != nil {
		return Response{}, err
	}
	defer release()
	cmd.Rules = rules
	return s.runInMode(ctx, cmd)
}

func cmp(a, b time.Duration) time.Duration {
	if a > 0 {
		return a
	}
	return b
}

func echoes(line, cmd string) bool {
	line, cmd = strings.TrimSpace(line), strings.TrimSpace(cmd)
	return line != "" && (strings.HasSuffix(line, cmd) || strings.HasPrefix(cmd, line))
}

// String identifies the session without device data.
func (s *Session) String() string { return fmt.Sprintf("terminal.Session(%s)", s.mode) }

// Healthy reports whether the session is still synchronized with the
// device. After a timeout, a closed stream or an abort that did not find
// the prompt again, every call fails with CodeClosed and reason
// "desynced"; the caller should close the session.
func (s *Session) Healthy() bool { return !s.broken && s.x.Err() == nil }

// Done is closed when the device side of the session ends: the stream
// closed or failed, or the session was closed. A pool can select on it to
// drop a dead session without sending anything.
func (s *Session) Done() <-chan struct{} { return s.x.Done() }

// runInMode shares the deadline between mode transitions and the command.
func (s *Session) runInMode(ctx context.Context, cmd Command) (Response, error) {
	if cmd.Mode != ModeAny && cmd.Mode != s.mode {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, cmp(cmd.Timeout, s.o.Timeout))
		defer cancel()
	}
	if err := s.enter(ctx, cmd.Mode); err != nil {
		return Response{}, err
	}
	return s.run(ctx, cmd)
}

// pin compiles the prompts for host ("" means any hostname).
func (s *Session) pin(host string) error {
	ps := make([]modePrompt, len(s.c.g.Prompts))
	for i, p := range s.c.g.Prompts {
		re, err := p.compile(host)
		if err != nil {
			return failure.Wrap(failure.CodeInvalid, "terminal: prompt", err)
		}
		ps[i] = modePrompt{mode: p.Mode, matcher: re, re: regexp.MustCompile(p.expression(host))}
	}
	s.prompts, s.host = ps, host
	return nil
}

func (s *Session) acquire() (func(), error) {
	if !s.busy.CompareAndSwap(false, true) {
		return nil, failure.New(failure.CodeBusy, "terminal")
	}
	if s.broken {
		s.busy.Store(false)
		return nil, failure.New(failure.CodeClosed, "terminal").Because(string(ReasonDesynced))
	}
	if err := s.x.Err(); err != nil {
		// The device hung up: fail before sending anything.
		s.busy.Store(false)
		return nil, failure.Wrap(failure.CodeClosed, "terminal", err)
	}
	return func() { s.busy.Store(false) }, nil
}

func (s *Session) login(ctx context.Context) error {
	timeout := s.c.g.Login.Timeout
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	d := &loginDialogue{s: s, answered: map[string]int{}}
	cases := s.promptCases()
	n := len(cases)
	cases = append(cases, d.cases()...)
	r, err := s.x.Expect(ctx, cases, expect.WithTimeout(timeout))
	if err != nil {
		if errors.Is(err, expect.ErrTimeout) && d.sent() {
			// The device went silent after a credential: a refusal that
			// does not prompt again.
			_, err = d.refused()
		}
		return s.fail("terminal: login", err)
	}
	if r.CaseIndex >= n {
		return failure.New(failure.CodeProtocol, "terminal: login")
	}
	s.banner = d.text.String() + r.Before
	return s.arrive(r)
}

// loginDialogue is the state of one login: what was received and which
// credentials were already sent. Each is sent at most once.
type loginDialogue struct {
	s                *Session
	text             strings.Builder
	sentUser, sentPw bool
	answered         map[string]int
}

func (d *loginDialogue) sent() bool { return d.sentUser || d.sentPw }

func (d *loginDialogue) collect(r expect.Result) {
	d.text.WriteString(r.Before)
	d.text.WriteString(r.Match)
}

// refused classifies a refused login: locked, or a plain failure.
func (d *loginDialogue) refused() (expect.Action, error) {
	for _, line := range render(d.text.String()) {
		if _, ok := match(d.s.c.g.Login.Locked, line); ok {
			return stop(failure.CodeLocked, ReasonLocked)
		}
	}
	return stop(failure.CodeAuth, ReasonLoginFailed)
}

// credential answers a credential prompt once; a second prompt for the
// same credential is a refusal.
func (d *loginDialogue) credential(sent *bool, value func() string) expect.Handler {
	return func(ctx context.Context, x *expect.Session, r expect.Result) (expect.Action, error) {
		d.collect(r)
		v := value()
		if *sent || v == "" {
			return d.refused()
		}
		*sent = true
		_, err := x.SendLine(ctx, v)
		return expect.Continue, err
	}
}

func (d *loginDialogue) rule(rl Rule) expect.Handler {
	return func(ctx context.Context, _ *expect.Session, r expect.Result) (expect.Action, error) {
		d.collect(r)
		if !within(rl, d.answered) {
			return d.refused()
		}
		return expect.Continue, d.s.reply(ctx, rl.Reply)
	}
}

func (d *loginDialogue) cases() []expect.Case {
	s := d.s
	var cases []expect.Case
	user := d.credential(&d.sentUser, func() string { return s.creds.Username })
	for _, re := range s.c.user {
		cases = append(cases, expect.Case{Pattern: re, Handler: user})
	}
	pw := d.credential(&d.sentPw, s.creds.Password.Reveal)
	for _, re := range s.c.pass {
		cases = append(cases, expect.Case{Pattern: re, Handler: pw})
	}
	for _, rl := range slices.Concat(s.c.g.Login.Banner, s.c.g.Login.Expired) {
		cases = append(cases, expect.Case{Pattern: rl.matcher, Handler: d.rule(rl)})
	}
	return append(cases, expect.Case{Pattern: expect.EOF(), Handler: func(context.Context, *expect.Session, expect.Result) (expect.Action, error) {
		if d.sent() {
			return d.refused()
		}
		return stop(failure.CodeClosed, "")
	}})
}

func (s *Session) reply(ctx context.Context, r Reply) error {
	text := r.Text
	switch r.Secret {
	case SecretUsername:
		text = s.creds.Username
	case SecretPassword:
		text = s.creds.Password.Reveal()
	case SecretEnable:
		text = s.creds.Enable.Reveal()
	case NoSecret:
		if !r.Value.Empty() {
			text = r.Value.Reveal()
		}
	}
	if r.Raw {
		_, err := s.x.Send(ctx, text)
		return err
	}
	_, err := s.x.SendLine(ctx, text)
	return err
}

// promptCases match prompts without including them in collected output.
func (s *Session) promptCases() []expect.Case {
	cases := make([]expect.Case, len(s.prompts))
	for i, p := range s.prompts {
		cases[i] = expect.Case{Pattern: p.matcher, Omit: true, Settle: s.o.PromptSettle}
	}
	return cases
}

// arrive records the prompt a prompt case matched and learns the host.
func (s *Session) arrive(r expect.Result) error {
	mode, ok := s.classify(r.CaseIndex, r.Match)
	if !ok {
		return failure.New(failure.CodeProtocol, "terminal: prompt").Because("excluded_prompt")
	}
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

func (s *Session) run(ctx context.Context, cmd Command) (Response, error) {
	if s.o.Guard != nil {
		if err := s.o.Guard(ctx, cmd); err != nil {
			return Response{}, err
		}
	}
	r, err := s.exchange(ctx, cmd)
	s.observeCommand(r, err)
	return r, err
}

func (s *Session) observeCommand(r Response, err error) {
	if s.o.Observe != nil && r.Command != "" {
		s.o.Observe(Event{WriteReceipt: r.WriteReceipt, Command: r.Command, Mode: s.mode, Verdict: r.Verdict,
			Reason: r.Reason(), Answered: r.Answered, Bytes: len(r.Raw), Duration: r.Duration, Failure: failure.Primary(err)})
	}
}

// maskIf returns the command text, masked when sensitive.
func maskIf(cmd Command) string {
	if cmd.Sensitive {
		return secret.Mask
	}
	return cmd.Text
}

func (s *Session) exchange(ctx context.Context, cmd Command) (Response, error) {
	rules, err := compileRules(cmd.Rules)
	if err != nil {
		return Response{}, failure.Wrap(failure.CodeInvalid, "terminal: command", err)
	}
	x := &exchange{s: s, cmd: cmd, counts: map[string]int{}}
	cases := s.promptCases()
	n := len(cases)
	cases = append(cases, x.cases(slices.Concat(rules, s.c.g.Rules))...)
	ctx, cancel := context.WithTimeout(ctx, cmp(cmd.Timeout, s.o.Timeout))
	defer cancel()
	opts := []expect.MatchOption{expect.WithTimeout(expect.NoTimeout), expect.WithOutputLimit(s.o.MaxOutput)}
	if cmd.Idle > 0 {
		opts = append(opts, expect.WithIdleTimeout(cmd.Idle))
	}
	for _, rule := range rules {
		if !rule.Reply.Value.Empty() {
			if err := s.x.Redact(rule.Reply.Value.Reveal()); err != nil {
				return Response{}, s.fail("terminal: redact", err)
			}
		}
	}
	r, pending, err := s.sendAndWait(ctx, cmd, cases, opts...)
	if err != nil {
		return pending, err
	}
	if r.CaseIndex >= n {
		s.broken = true
		return pending, pending.unanswered(failure.New(failure.CodeProtocol, "terminal: command"))
	}
	if err := s.arrive(r); err != nil {
		s.broken = true
		return pending, pending.unanswered(err)
	}
	raw := r.Output
	for _, rule := range rules {
		if !rule.Reply.Value.Empty() {
			raw = strings.ReplaceAll(raw, rule.Reply.Value.Reveal(), secret.Mask)
		}
	}
	resp := s.response(cmd, raw, r.Match)
	resp.WriteReceipt = pending.WriteReceipt
	resp.Answered, resp.Duration = x.answered, pending.Duration
	return resp, nil
}

// The terminal owns the receive lease for the operation. Keep the initial
// write separate from writes made by response handlers during the wait.
func (s *Session) sendAndWait(ctx context.Context, cmd Command, cases []expect.Case, opts ...expect.MatchOption) (expect.Result, Response, error) {
	if cmd.Sensitive {
		if err := s.x.Redact(cmd.Text); err != nil {
			return expect.Result{}, Response{}, s.fail("terminal: redact", err)
		}
	}
	if s.c.g.EchoSync && !cmd.Sensitive {
		opts = append(opts, expect.WithEcho())
	} else {
		s.discardStale(ctx)
	}
	start := s.o.Now()
	r, err := s.x.Exchange(ctx, cmd.Text, cases, opts...)
	pending := Response{Command: maskIf(cmd), Verdict: Unanswered, Duration: s.o.Now().Sub(start),
		WriteReceipt: WriteReceipt{Started: start.UTC(), Written: r.Written, Sent: r.Sent}}
	if err != nil {
		if !r.Sent {
			if _, admitted := errors.AsType[*expect.WriteError](err); !admitted {
				if ctx.Err() != nil && s.x.Err() == nil {
					return expect.Result{}, Response{}, classify("terminal: send", err)
				}
				return expect.Result{}, Response{}, s.fail("terminal: send", err)
			}
			return r, pending, pending.unanswered(s.fail("terminal: send", err))
		}
		err = pending.unanswered(s.failed(ctx, err))
	}
	return r, pending, err
}

func (r Response) unanswered(err error) error {
	return &CommandError{WriteReceipt: r.WriteReceipt, Cause: err}
}

// abort cancels a pending question or output and waits briefly for the
// prompt so the session stays usable. It reports whether the prompt came
// back.
func (s *Session) abort(ctx context.Context) bool {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	key := s.c.g.Abort
	if key == "" {
		key = "\x03"
	}
	if _, err := s.x.Send(ctx, key); err != nil {
		return false
	}
	r, err := s.x.Expect(ctx, s.promptCases(), expect.WithTimeout(expect.NoTimeout))
	return err == nil && s.arrive(r) == nil
}

// resync aborts and keeps err; a failed abort breaks the session.
func (s *Session) resync(ctx context.Context, err error) error {
	if !s.abort(ctx) {
		s.broken = true
		_ = s.Close()
	}
	return err
}

// anything matches all pending input.
var anything = expect.MustCompile(`(?s).+`)

// discardStale drops input that arrived after the last prompt and before
// the next command: late output, asynchronous messages or a prompt left
// behind. Matched against the next command, it would answer it and put
// every later response one command behind.
func (s *Session) discardStale(ctx context.Context) {
	r, err := s.x.Poll(ctx, []expect.Case{{Name: "stale", Pattern: anything}})
	if err == nil && r.Match != "" {
		s.o.Logger.DebugContext(ctx, "terminal: discarded stale input", "bytes", len(r.Match))
	}
}

// response renders and classifies the output of cmd.
func (s *Session) response(cmd Command, raw, prompt string) Response {
	text, enc := decode([]byte(raw))
	if s.o.Charset != nil {
		enc = charsetName(s.o.Charset)
	}
	lines := render(text)
	if s.c.g.EchoSync && len(lines) > 0 && strings.TrimSpace(lines[0]) == "" {
		lines = lines[1:] // the line ending after the synchronized echo
	}
	full := strings.Join(lines, "\n")
	if p := strings.TrimSpace(strings.Trim(prompt, "\r\n\x00")); p != "" {
		full = strings.TrimRight(full, "\n") + "\n" + p
	}
	// The first line is the echo of the command.
	if len(lines) > 0 && echoes(lines[0], cmd.Text) {
		lines = lines[1:]
	}
	resp := Response{Command: cmd.Text, Raw: full, Prompt: s.prompt, Mode: s.mode, Encoding: enc}
	return s.c.classifyBody(cmd, resp, lines)
}

func (c *compiled) classifyBody(cmd Command, resp Response, lines []string) Response {
	if cmd.Sensitive {
		resp.Command, resp.Raw = secret.Mask, ""
	}
	fail, _ := compileSigs(cmd.Fail) // validated by Command.Validate
	for _, l := range lines {
		if anyMatch(c.async, l) {
			resp.Notices = append(resp.Notices, Issue{Reason: ReasonAsync, Line: len(resp.Body) + 1})
			continue
		}
		resp.Body = append(resp.Body, l)
		if sg, ok := matchAny(l, c.errors, fail); ok {
			resp.Issues = append(resp.Issues, Issue{Reason: sg.Reason, Line: len(resp.Body)})
		} else if sg, ok := match(c.warnings, l); ok {
			resp.Notices = append(resp.Notices, Issue{Reason: sg.Reason, Line: len(resp.Body)})
		}
	}
	for len(resp.Body) > 0 && strings.TrimSpace(resp.Body[len(resp.Body)-1]) == "" {
		resp.Body = resp.Body[:len(resp.Body)-1]
	}
	if len(resp.Issues) > 0 {
		resp.Verdict = Rejected
	}
	return resp
}

// fail classifies an expect error and breaks the session: after it the
// conversation state is unknown.
func (s *Session) fail(op string, err error) error {
	s.broken = true
	_ = s.Close()
	return classify(op, err)
}

// classify maps an expect error to a failure code.
func classify(op string, err error) error {
	if _, ok := errors.AsType[*failure.Error](err); ok {
		return err
	}
	var code failure.Code
	switch {
	case errors.Is(err, context.Canceled):
		code = failure.CodeCancelled
	case errors.Is(err, os.ErrDeadlineExceeded), errors.Is(err, context.DeadlineExceeded), errors.Is(err, expect.ErrTimeout), errors.Is(err, expect.ErrIdleTimeout):
		code = failure.CodeTimeout
	case errors.Is(err, expect.ErrBufferLimit):
		code = failure.CodeLimit
	case errors.Is(err, expect.ErrClosed), errors.Is(err, io.EOF), errors.Is(err, io.ErrClosedPipe):
		code = failure.CodeClosed
	default:
		if _, ok := errors.AsType[*expect.WriteError](err); ok {
			code = failure.CodeClosed
		} else {
			code = failure.CodeInternal
		}
	}
	return failure.Wrap(code, op, err)
}

// failed classifies a failed command and resynchronizes the session when
// the device may still be waiting on a question or streaming output.
func (s *Session) failed(ctx context.Context, err error) error {
	if errors.Is(err, expect.ErrIdleTimeout) {
		return s.resync(ctx, failure.Wrap(failure.CodeInteraction, "terminal: command", err).Because(string(ReasonStalled)))
	}
	if errors.Is(err, expect.ErrOutputLimit) {
		return s.resync(ctx, failure.Wrap(failure.CodeLimit, "terminal: response", err))
	}
	if code := failure.Primary(err); code == failure.CodeInteraction || code == failure.CodeLimit {
		return s.resync(ctx, classify("terminal: command", err))
	}
	return s.fail("terminal: command", err)
}

// exchange tracks the questions answered during one command.
type exchange struct {
	s        *Session
	cmd      Command
	answered []string
	counts   map[string]int
}

// pager answers a pager prompt.
func (x *exchange) pager(rl Rule) expect.Handler {
	return func(ctx context.Context, _ *expect.Session, _ expect.Result) (expect.Action, error) {
		return expect.Continue, x.s.reply(ctx, rl.Reply)
	}
}

// rule answers a known question within its risk and limit.
func (x *exchange) rule(rl Rule) expect.Handler {
	return func(ctx context.Context, _ *expect.Session, _ expect.Result) (expect.Action, error) {
		if rl.Risk > x.cmd.Allow {
			return stop(failure.CodeInteraction, ReasonDisruptive)
		}
		if !within(rl, x.counts) {
			return stop(failure.CodeInteraction, ReasonUnanswered)
		}
		x.answered = append(x.answered, rl.Name)
		return expect.Continue, x.s.reply(ctx, rl.Reply)
	}
}

// cases are, after the prompts: pagers, known questions, unknown
// questions (abort) and end of stream.
func (x *exchange) cases(rules []Rule) []expect.Case {
	var cases []expect.Case
	for _, rl := range x.s.c.g.Pager {
		cases = append(cases, expect.Case{Pattern: rl.matcher, Omit: true, Handler: x.pager(rl)})
	}
	for _, rl := range rules {
		cases = append(cases, expect.Case{Pattern: rl.matcher, Handler: x.rule(rl)})
	}
	for _, re := range x.s.c.questions {
		cases = append(cases, expect.Case{Pattern: re, Handler: func(context.Context, *expect.Session, expect.Result) (expect.Action, error) {
			return stop(failure.CodeInteraction, ReasonUnanswered)
		}})
	}
	return append(cases, expect.Case{Pattern: expect.EOF(), Handler: peerEOF})
}

func peerEOF(context.Context, *expect.Session, expect.Result) (expect.Action, error) {
	return expect.Return, io.EOF
}
