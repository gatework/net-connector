package terminal

import (
	"cmp"
	"context"
	"errors"
	"io"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/gatework/expect"
	"github.com/gatework/net-connector/internal/extension"
	"github.com/gatework/netops/v2/failure"
	"github.com/gatework/netops/v2/secret"
)

// stopError ends an Expect loop from a handler; err says why.
type stopError struct{ err error }

func (e *stopError) Error() string { return e.err.Error() }
func (e *stopError) Unwrap() error { return e.err }

func stop(code failure.Code, reason Reason) (expect.Action, error) {
	return expect.Return, &stopError{failure.New(code, "terminal").Because(string(reason))}
}

// within counts an answer of rl and reports whether its limit allows it.
func within(rl Rule, answered map[string]int) bool {
	if rl.Limit < 0 {
		return true // Only a pager can be unlimited.
	}
	answered[rl.Name]++
	return answered[rl.Name] <= max(1, rl.Limit)
}

func (c Credentials) value(which Secret) string {
	switch which {
	case SecretUsername:
		return c.Username
	case SecretPassword:
		return c.Password.Reveal()
	case SecretEnable:
		return c.Enable.Reveal()
	case NoSecret:
		return ""
	}
	return ""
}

func (s *Session) reply(ctx context.Context, text string, raw bool) error {
	if raw {
		_, err := s.x.Send(ctx, text)
		return err
	}
	_, err := s.x.SendLine(ctx, text)
	return err
}

// run shares one deadline across mode transitions, writes and replies.
// Commands, procedure steps and script steps arrive with compiled rules.
func (s *Session) run(ctx context.Context, cmd Command, until ...expect.Case) (commandResult, error) {
	timeout := cmd.Timeout
	if timeout <= 0 {
		timeout = s.o.Timeout
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	if err := s.checkMode(cmd.RequireMode); err != nil {
		return commandResult{}, err
	}
	if cmd.Mode != ModeAny {
		if err := s.enter(ctx, cmd.Mode); err != nil {
			return commandResult{}, err
		}
	}
	return s.command(ctx, cmd, until)
}

func maskIf(cmd Command) string {
	if cmd.Sensitive {
		return secret.Mask
	}
	return cmd.Text
}

// protectReplies runs under the dialogue lease before the first command.
// A later step's reply may already occur in an earlier response or capture.
func (s *Session) protectReplies(rules []Rule) error {
	for _, rule := range rules {
		value := rule.Reply.Value
		if value.Empty() {
			continue
		}
		s.remember(value)
		if err := s.x.Redact(value.Reveal()); err != nil {
			return s.fail("terminal: redact", err)
		}
	}
	return nil
}

func (s *Session) exchange(ctx context.Context, cmd Command, until []expect.Case) (commandResult, error) {
	bound, err := s.reserveOutput(ctx, cmd.MaxOutput)
	if err != nil {
		return commandResult{}, err
	}
	defer bound.release()
	x := &exchange{s: s, allow: cmd.Allow, counts: map[string]int{}}
	opts := append(bound.options(), expect.WithRules(x.cases(cmd.Rules)...))
	if cmd.Idle > 0 {
		opts = append(opts, expect.WithIdleTimeout(cmd.Idle))
	}
	r, pending, err := s.sendAndWait(ctx, cmd, until, opts...)
	// Replies already sent are evidence even when the final verdict is
	// lost. Keep only their rule names, never the answer text.
	pending.Answered = x.answered
	if err != nil {
		return commandResult{Response: pending}, err
	}
	s.question = ""
	if len(until) > 0 && r.Scope == expect.ScopeCase {
		s.question = Reason(r.Name)
		s.emit(ctx, Event{Kind: Question})
	} else {
		if r.Scope == expect.ScopeBefore {
			r.CaseIndex = r.RuleIndex
		}
		if err := s.arrive(ctx, r); err != nil {
			return commandResult{Response: pending}, pending.unanswered(s.fail("terminal: command", err))
		}
	}
	prompt := r.Match
	if s.question != "" {
		prompt = ""
	}
	resp, size, err := s.boundedResponse(cmd, r.Output, prompt, bound.limit, extension.Configuration(ctx))
	if err != nil {
		return commandResult{Response: pending}, pending.unanswered(err)
	}
	if err := bound.charge(ctx, size); err != nil {
		return commandResult{Response: pending}, pending.unanswered(err)
	}
	if s.question != "" {
		resp.Prompt = ""
		resp.Notices = append(resp.Notices, Issue{Reason: s.question, Line: len(resp.body)})
	}
	resp.WriteReceipt = pending.WriteReceipt
	resp.Answered, resp.Duration = pending.Answered, pending.Duration
	return resp, nil
}

// Retain the first write even if a callback exits before Exchange returns.
// Pager replies and abort keys cannot replace the command's byte count.
func (s *Session) trackSend(ev expect.Event) {
	if ev.Op != expect.OpSend || !s.awaitingSend {
		return
	}
	s.awaitingSend = false
	if ev.Err != expect.ClassNone {
		return
	}
	s.initialWrite = WriteReceipt{Sent: true, Written: ev.Bytes}
	if s.o.CommandSent != nil && s.question == "" {
		s.commandDone = s.o.CommandSent()
	}
}

// The terminal owns the receive lease for the operation. Keep the initial
// write separate from writes made by response handlers during the wait.
func (s *Session) sendAndWait(ctx context.Context, cmd Command, until []expect.Case, opts ...expect.MatchOption) (expect.Result, Response, error) {
	if cmd.Sensitive {
		if s.recording != nil {
			s.recording.stop()
		}
		if err := s.x.Redact(cmd.Text); err != nil {
			return expect.Result{}, Response{}, s.fail("terminal: redact", err)
		}
	}
	if s.c.g.EchoSync && !cmd.Sensitive {
		opts = append(opts, expect.WithEcho())
	}
	// Stale response data may be discarded between independent commands.
	// Once a question is open, even a same-mode prompt expires the answer.
	if s.question == "" && cmd.RequireMode == ModeAny {
		if err := s.discardStale(ctx); err != nil {
			return expect.Result{}, Response{}, err
		}
	}
	// Guard both the initial line and the handler replies at admission.
	// A second frame can arrive during a callback or a blocking write.
	opts = append(opts, expect.WithEmptyInput())
	start := s.o.Now()
	if s.o.CommandSent != nil || s.o.Observe != nil {
		s.awaitingSend = true
		defer s.endTracking()
	}
	r, err := s.exchangeLine(ctx, cmd.Text, until, opts)
	pending := Response{Command: maskIf(cmd), Verdict: Unanswered, Duration: s.o.Now().Sub(start),
		Started: start.UTC(), Written: r.Written, Sent: r.Sent}
	if _, admitted := errors.AsType[*expect.WriteError](err); !admitted && errors.Is(err, expect.ErrPendingInput) {
		err = s.inputChanged(ctx, r.Sent || s.question != "" || cmd.RequireMode != ModeAny)
		if r.Sent {
			// A declined reply cannot erase the original command's write.
			return r, pending, pending.unanswered(err)
		}
		return expect.Result{}, Response{}, err
	}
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

// A prompt ends the dialogue even when a broader question starts earlier.
// With Until, use three separate groups so automatic replies still compete
// by earliest match. Remove the temporary rules before any recovery poll.
func (s *Session) exchangeLine(ctx context.Context, text string, until []expect.Case, opts []expect.MatchOption) (expect.Result, error) {
	prompts := s.promptCases()
	if len(until) == 0 {
		return s.x.Exchange(ctx, text, prompts, opts...)
	}
	if err := s.x.SetRules(prompts, nil); err != nil {
		return expect.Result{}, err
	}
	defer func() { _ = s.x.SetRules(nil, nil) }() // Empty rule sets always validate.
	return s.x.Exchange(ctx, text, until, opts...)
}

func (s *Session) endTracking() {
	s.awaitingSend = false
	done := s.commandDone
	s.commandDone = nil
	if done != nil {
		done()
	}
}

func (r Response) unanswered(err error) error {
	return &CommandError{WriteReceipt: r.WriteReceipt, Cause: err}
}

// abort cancels a pending question or output and waits briefly for the
// prompt so the session stays usable. It reports whether the prompt came
// back.
func (s *Session) abort(ctx context.Context) (ok bool) {
	s.emit(ctx, Event{Kind: Abort})
	defer func() {
		ev := Event{Kind: Resync}
		if !ok {
			ev.Failure = failure.CodeClosed
		}
		s.emit(ctx, ev)
	}()
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	limit := cmp.Or(s.pendingLimit(ctx), s.o.MaxOutput)
	if err := s.sendAbort(ctx, limit); err != nil {
		return false
	}
	r, err := s.x.Expect(ctx, s.promptCases(), expect.WithTimeout(expect.NoTimeout), expect.WithPendingLimit(limit))
	if err != nil {
		return false
	}
	// Only the settled final prompt proves recovery. An earlier redraw
	// can still revoke write access, even if the role changes back.
	if _, err := s.observePrompts(ctx, r.Before); err != nil {
		return false
	}
	return s.arrive(ctx, r) == nil && ctx.Err() == nil && s.x.Err() == nil
}

// sendAbort consumes any old prompt before sending the raw key. Poll
// selects exactly one handler, even for an empty snapshot. Sending with
// its context rejects input that arrived during the prompt checks.
func (s *Session) sendAbort(ctx context.Context, limit int) error {
	send := func(ctx context.Context, x *expect.Session, r expect.Result) (expect.Action, error) {
		if r.Match != "" {
			if _, err := s.inspectPending(ctx, r.Match); err != nil {
				return expect.Return, err
			}
		}
		_, err := x.Send(ctx, cmp.Or(s.c.g.Abort, "\x03"))
		return expect.Return, err
	}
	_, err := s.x.Poll(ctx, []expect.Case{
		{Name: "stale", Pattern: anything, Handler: send},
		{Name: "empty", Pattern: expect.Timeout(), Handler: send},
	}, expect.WithPendingLimit(limit), expect.WithEmptyInput())
	return err
}

// resync aborts and keeps err; a failed abort breaks the session.
func (s *Session) resync(ctx context.Context, err error) error {
	s.question = ""
	if !s.abort(ctx) {
		s.broken.Store(true)
		_ = s.Close()
	}
	return err
}

// anything matches all pending input.
var anything = expect.MustCompile(`(?s).+`)

// inputChanged never attempts an abort or another reply. Only a prompt
// proves the peer left the interrupted dialogue in a usable state.
func (s *Session) inputChanged(ctx context.Context, needPrompt bool) error {
	s.question = ""
	err := failure.New(failure.CodeProtocol, "terminal: send").Because("input_changed")
	atPrompt, pendingErr := s.readPending(ctx)
	if needPrompt && !atPrompt {
		return s.fail("terminal: pending reply", err)
	}
	if pendingErr != nil {
		return pendingErr
	}
	return err
}

func (s *Session) discardStale(ctx context.Context) error {
	_, err := s.readPending(ctx)
	return err
}

func (s *Session) readPending(ctx context.Context) (bool, error) {
	r, err := s.x.Poll(ctx, []expect.Case{{Name: "stale", Pattern: anything}}, expect.WithPendingLimit(s.pendingLimit(ctx)))
	if errors.Is(err, expect.ErrTimeout) {
		return false, nil
	}
	if err != nil {
		if ctx.Err() != nil && s.x.Err() == nil {
			return false, classify("terminal: pending input", err)
		}
		return false, s.fail("terminal: pending input", err)
	}
	return s.inspectPending(ctx, r.Match)
}

// A redrawn prompt can report a role change while a policy blocked.
// Inspect all matching lines in order, including earlier loss of access
// followed by an immediate promotion. Only a final prompt proves sync.
func (s *Session) inspectPending(ctx context.Context, text string) (bool, error) {
	s.o.Logger.DebugContext(ctx, "terminal: pending input")
	prior := s.mode
	atPrompt, err := s.observePrompts(ctx, text)
	if err != nil {
		return false, s.fail("terminal: pending prompt", err)
	}
	if prior != s.mode {
		return atPrompt, failure.New(failure.CodeProtocol, "terminal: pending prompt").Because("unexpected_mode")
	}
	if s.o.Recheck != nil {
		return atPrompt, s.o.Recheck(ctx)
	}
	return atPrompt, nil
}

func (s *Session) observePrompts(ctx context.Context, text string) (bool, error) {
	atPrompt := false
	for line := range strings.FieldsFuncSeq(text, func(c rune) bool { return c == '\n' || c == '\r' }) {
		atPrompt = false
		for i, p := range s.prompts {
			if !p.re.MatchString(line) {
				continue
			}
			if err := s.arrive(ctx, expect.Result{CaseIndex: i, Match: line}); err != nil {
				return false, err
			}
			atPrompt = true
			break
		}
	}
	return atPrompt, nil
}

// fail classifies an expect error and breaks the session: after it the
// conversation state is unknown.
func (s *Session) fail(op string, err error) error {
	s.question = ""
	s.broken.Store(true)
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
	case errors.Is(err, expect.ErrPendingInput):
		return failure.Wrap(failure.CodeProtocol, op, err).Because("input_changed")
	case errors.Is(err, context.Canceled):
		code = failure.CodeCancelled
	case errors.Is(err, os.ErrDeadlineExceeded), errors.Is(err, context.DeadlineExceeded), errors.Is(err, expect.ErrTimeout), errors.Is(err, expect.ErrIdleTimeout):
		code = failure.CodeTimeout
	case errors.Is(err, expect.ErrBufferLimit), errors.Is(err, expect.ErrOutputLimit):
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
	if errors.Is(err, expect.ErrBufferLimit) {
		return s.fail("terminal: pending limit", err)
	}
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
	allow    Risk
	answered []string
	counts   map[string]int
	sent     []secret.Secret
}

// pager answers a pager prompt.
func (x *exchange) pager(rl Rule) expect.Handler {
	return func(ctx context.Context, _ *expect.Session, _ expect.Result) (expect.Action, error) {
		if !within(rl, x.counts) {
			return stop(failure.CodeInteraction, ReasonUnanswered)
		}
		x.s.emit(ctx, Event{Kind: Page})
		return expect.Continue, x.s.reply(ctx, rl.Reply.Text, rl.Reply.Raw)
	}
}

// Alternative prompts may have different rule names for the same credential.
func (x *exchange) answer(r Reply) (text string, ok bool) {
	v := r.Value
	if r.Secret != NoSecret {
		v = secret.New(x.s.creds.value(r.Secret))
	} else if v.Empty() {
		return r.Text, true
	}
	if v.Empty() || slices.Contains(x.sent, v) || validateText("credential", v.Reveal()) != nil {
		return "", false
	}
	x.s.remember(v)
	x.sent = append(x.sent, v)
	return v.Reveal(), true
}

// rule answers a known question within its risk and limit.
func (x *exchange) rule(rl Rule) expect.Handler {
	return func(ctx context.Context, _ *expect.Session, _ expect.Result) (expect.Action, error) {
		x.s.emit(ctx, Event{Kind: Question, Risk: rl.Risk})
		if rl.Risk > x.allow {
			return stop(failure.CodeInteraction, ReasonDisruptive)
		}
		if !within(rl, x.counts) {
			return stop(failure.CodeInteraction, ReasonUnanswered)
		}
		text, ok := x.answer(rl.Reply)
		if !ok {
			return stop(failure.CodeInteraction, ReasonUnanswered)
		}
		if err := x.s.reply(ctx, text, rl.Reply.Raw); err != nil {
			return expect.Continue, err
		}
		x.answered = append(x.answered, rl.Name)
		sensitive := rl.Reply.Secret != NoSecret || !rl.Reply.Value.Empty()
		x.s.emit(ctx, Event{Kind: ReplySent, Risk: rl.Risk, Sensitive: sensitive, Sent: true})
		return expect.Continue, nil
	}
}

// cases are, after the prompts: pagers, known questions, unknown
// questions (abort) and end of stream.
func (x *exchange) cases(rules []Rule) []expect.Case {
	c := x.s.c
	cases := make([]expect.Case, 0, len(c.g.Pager)+len(rules)+len(c.g.Rules)+len(c.questions)+1)
	for _, rl := range c.g.Pager {
		cases = append(cases, expect.Case{Pattern: rl.matcher, Omit: true, Limit: expect.Unlimited, Handler: x.pager(rl)})
	}
	for _, group := range [][]Rule{rules, c.g.Rules} {
		for _, rl := range group {
			cases = append(cases, expect.Case{Pattern: rl.matcher, Limit: expect.Unlimited, Handler: x.rule(rl)})
		}
	}
	for _, re := range c.questions {
		cases = append(cases, expect.Case{Pattern: re, Handler: func(ctx context.Context, _ *expect.Session, _ expect.Result) (expect.Action, error) {
			x.s.emit(ctx, Event{Kind: Question, Failure: failure.CodeInteraction})
			return stop(failure.CodeInteraction, ReasonUnanswered)
		}})
	}
	return append(cases, expect.Case{Pattern: expect.EOF(), Handler: peerEOF})
}

func peerEOF(context.Context, *expect.Session, expect.Result) (expect.Action, error) {
	return expect.Return, io.EOF
}
