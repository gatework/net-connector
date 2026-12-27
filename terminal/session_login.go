package terminal

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/gatework/expect"
	"github.com/gatework/netops/v2/failure"
)

// Login authenticates, learns the hostname, escalates privilege when the
// grammar needs it and runs the preparation commands.
func (s *Session) Login(ctx context.Context) error {
	release, err := s.acquire()
	if err != nil {
		return err
	}
	defer release()
	timeout := s.c.g.Login.Timeout
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	ctx, cancel := context.WithTimeoutCause(ctx, timeout, expect.ErrTimeout)
	defer cancel()
	s.emit(ctx, Event{Kind: LoginStart})
	err = s.login(ctx)
	s.emit(ctx, Event{Kind: LoginDone, Failure: failure.Primary(err)})
	if err != nil {
		return err
	}
	s.emit(ctx, Event{Kind: PreparationStart})
	err = s.prepare(ctx)
	s.emit(ctx, Event{Kind: PreparationDone, Failure: failure.Primary(err)})
	return err
}

func (s *Session) prepare(ctx context.Context) error {
	if err := s.enter(ctx, s.c.graph.dflt); err != nil {
		return err
	}
	for _, text := range s.c.g.Preparation {
		// Driver preparation is protocol traffic. It cannot be vetoed as
		// a user command, and remains bounded by the login deadline.
		step, cancel := context.WithTimeout(ctx, s.o.Timeout)
		r, err := s.observedExchange(step, Command{Text: text}, nil)
		cancel()
		if err != nil {
			return err
		}
		if !r.OK() {
			return failure.New(failure.CodeRejected, "terminal: prepare").Because(string(r.Reason()))
		}
	}
	return nil
}

func (s *Session) login(ctx context.Context) error {
	d := &loginDialogue{s: s, answered: map[string]int{}}
	cases := s.promptCases()
	n := len(cases)
	cases = append(cases, d.cases()...)
	// The prompt is omitted. Collect every earlier turn under one budget,
	// including input consumed by banner and credential handlers.
	bound, err := s.reserveOutput(ctx, 0)
	if err != nil {
		return err
	}
	defer bound.release()
	r, err := s.x.Expect(ctx, cases, append(bound.options(), expect.WithEmptyInput())...)
	if err != nil {
		if errors.Is(context.Cause(ctx), expect.ErrTimeout) {
			// Some devices print the refusal and go quiet without prompting again.
			if _, refusal := d.refusal(r.Before, d.endCode(failure.CodeUnset)); refusal != nil {
				err = refusal
			}
		}
		return s.fail("terminal: login", err)
	}
	if r.CaseIndex >= n {
		return failure.New(failure.CodeProtocol, "terminal: login")
	}
	// A failed attempt can end at a prompt. Only interpret refusals
	// after a credential, so a pre-login banner is not a verdict.
	if d.sent() {
		if _, err := d.refusal(r.Before, failure.CodeUnset); err != nil {
			return s.fail("terminal: login", err)
		}
	}
	banner := s.redactor.Redact(r.Output)
	if err := bound.charge(ctx, len(banner)); err != nil {
		return s.fail("terminal: login", err)
	}
	s.stateMu.Lock()
	s.banner = banner
	s.stateMu.Unlock()
	if err := s.arrive(ctx, r); err != nil {
		return s.fail("terminal: login", err)
	}
	return nil
}

// loginDialogue is the state of one login: what was received and which
// credentials were already sent. Each is sent at most once.
type loginDialogue struct {
	s        *Session
	answered map[string]int
}

func (d *loginDialogue) sent() bool {
	return d.s.offered[SecretUsername] || d.s.offered[SecretPassword]
}

// endCode treats a silent device as a refusal if it received a credential.
func (d *loginDialogue) endCode(fallback failure.Code) failure.Code {
	if d.sent() {
		return failure.CodeAuth
	}
	return fallback
}

// refusal checks the latest login output. A lockout takes precedence over
// a plain refusal. CodeUnset allows the dialogue to continue without evidence.
func (d *loginDialogue) refusal(text string, fallback failure.Code) (expect.Action, error) {
	code := fallback
	for _, line := range render(text) {
		if _, ok := match(d.s.c.g.Login.Locked, line); ok {
			return stop(failure.CodeLocked, ReasonLocked)
		}
		if _, ok := match(d.s.c.g.Login.Failed, line); ok {
			code = failure.CodeAuth
		}
	}
	if code == failure.CodeUnset {
		return expect.Continue, nil
	}
	if code == failure.CodeAuth {
		return stop(code, ReasonLoginFailed)
	}
	return stop(code, "")
}

// credential answers a credential prompt once; a second prompt for the
// same credential is a refusal.
func (d *loginDialogue) credential(which Secret) expect.Handler {
	return func(ctx context.Context, x *expect.Session, r expect.Result) (expect.Action, error) {
		kind := UsernamePrompt
		if which == SecretPassword {
			kind = PasswordPrompt
		}
		d.s.emit(ctx, Event{Kind: kind, Sensitive: true})
		v := d.s.creds.value(which)
		if d.s.offered[which] || v == "" {
			return d.refusal(r.Before, failure.CodeAuth)
		}
		if d.sent() {
			if action, err := d.refusal(r.Before, failure.CodeUnset); err != nil {
				return action, err
			}
		}
		d.s.offered[which] = true
		return sendCredential(ctx, x, v)
	}
}

// Validate a credential only when it will be written as a CLI line.
// An SSH transport can authenticate without using in-band login at all.
func sendCredential(ctx context.Context, x *expect.Session, value string) (expect.Action, error) {
	if err := validateText("credential", value); err != nil {
		return stop(failure.CodeInvalid, ReasonInvalidInput)
	}
	_, err := x.SendLine(ctx, value)
	return expect.Continue, err
}

func (d *loginDialogue) rule(rl Rule) expect.Handler {
	return func(ctx context.Context, _ *expect.Session, r expect.Result) (expect.Action, error) {
		if d.sent() {
			if action, err := d.refusal(r.Before, failure.CodeUnset); err != nil {
				return action, err
			}
		}
		if !within(rl, d.answered) {
			return d.refusal(r.Before, failure.CodeAuth)
		}
		err := d.s.reply(ctx, rl.Reply.Text, rl.Reply.Raw)
		if err == nil {
			d.s.emit(ctx, Event{Kind: ReplySent, Sensitive: true, Sent: true})
		}
		return expect.Continue, err
	}
}

func (d *loginDialogue) cases() []expect.Case {
	s := d.s
	var cases []expect.Case
	user := d.credential(SecretUsername)
	for _, re := range s.c.user {
		cases = append(cases, expect.Case{Pattern: re, Handler: user})
	}
	pw := d.credential(SecretPassword)
	for _, re := range s.c.pass {
		cases = append(cases, expect.Case{Pattern: re, Handler: pw})
	}
	for _, rl := range slices.Concat(s.c.g.Login.Banner, s.c.g.Login.Expired) {
		cases = append(cases, expect.Case{Pattern: rl.matcher, Handler: d.rule(rl)})
	}
	return append(cases, expect.Case{Pattern: expect.EOF(), Handler: func(_ context.Context, _ *expect.Session, r expect.Result) (expect.Action, error) {
		return d.refusal(r.Before, d.endCode(failure.CodeClosed))
	}})
}
