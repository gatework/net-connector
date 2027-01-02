package terminal

import (
	"cmp"
	"context"
	"time"

	"github.com/gatework/expect"
	"github.com/gatework/netops/v2/failure"
)

// CommandCheck is the business command about to be sent. Text is masked
// when Sensitive. Rules, captures and reply values never leave the engine.
type CommandCheck struct {
	// Step is the one-based position in a preview or script, zero for other sends.
	Step      int
	Text      string
	Sensitive bool
	Mode      Mode
	Risk      Risk
}

func (c Command) preview(step int) CommandCheck {
	return CommandCheck{Step: step, Text: maskIf(c), Sensitive: c.Sensitive, Mode: cmp.Or(c.Mode, c.RequireMode), Risk: c.Allow}
}

// EventKind identifies a point in a terminal dialogue.
type EventKind string

// Terminal event kinds. Command and mode start events have one completion.
const (
	LoginStart       EventKind = "login_start"
	LoginDone        EventKind = "login_done"
	UsernamePrompt   EventKind = "username_prompt"
	PasswordPrompt   EventKind = "password_prompt"
	EnablePrompt     EventKind = "enable_prompt"
	PreparationStart EventKind = "preparation_start"
	PreparationDone  EventKind = "preparation_done"
	ModeStart        EventKind = "mode_start"
	ModeDone         EventKind = "mode_done"
	ModeChanged      EventKind = "mode_changed"
	CommandStart     EventKind = "command_start"
	CommandDone      EventKind = "command_done"
	Page             EventKind = "page"
	ReplySent        EventKind = "answer"
	Question         EventKind = "question"
	Abort            EventKind = "abort"
	Resync           EventKind = "resync"
)

// Event is a metadata-only snapshot. Verdict is meaningful only for a
// completed Attempted command. Mode names outside the standard set are
// represented by "custom". No command, question or rule text is exposed.
type Event struct {
	// Step is the original one-based position in a script, zero otherwise.
	Step                       int
	Kind                       EventKind
	From, To, Mode             Mode
	Risk                       Risk
	Sensitive, Attempted, Sent bool
	Written, Bytes             int
	Verdict                    Verdict
	Failure                    failure.Code
	Duration                   time.Duration
}

func safeMode(m Mode) Mode {
	switch m {
	case modeOperational:
		return "operational"
	case ModeAny, ModeUser, ModePrivileged, ModeConfig, ModeConfigSub:
		return m
	default:
		return "custom"
	}
}

func (s *Session) emit(ctx context.Context, ev Event) {
	if s.o.Observe == nil {
		return
	}
	ev.Step = s.scriptStep
	ev.From, ev.To, ev.Mode = safeMode(ev.From), safeMode(ev.To), safeMode(s.mode)
	if ev.Sensitive {
		ev.Written, ev.Bytes = 0, 0
	}
	if ev.Failure != failure.CodeUnset && !ev.Failure.Valid() {
		ev.Failure = failure.CodeInternal
	}
	if s.interrupted && ev.Failure == failure.CodeUnset {
		ev.Failure = failure.CodeInternal
	}
	returned := false
	defer func() {
		if recover() != nil || returned {
			return
		}
		s.interrupt()
	}()
	s.o.Observe(ctx, ev)
	returned = true
}

// Goexit cannot resume a dialogue. Even a logout line could now become
// the answer to a pending question.
func (s *Session) interrupt() {
	if !s.interrupted {
		s.interrupted = true
		s.broken.Store(true)
		_ = s.Close()
	}
}

func (s *Session) command(ctx context.Context, cmd Command, until []expect.Case) (r commandResult, err error) {
	// A waiting policy must see any already buffered prompt evidence.
	if s.o.Guard != nil && s.o.PromptChanged != nil && s.question == "" && cmd.RequireMode == ModeAny {
		if err := s.discardStale(ctx); err != nil {
			return commandResult{}, err
		}
	}
	// Navigation and protocol answers are observed separately.
	check := CommandCheck{Step: s.scriptStep, Text: maskIf(cmd), Sensitive: cmd.Sensitive, Mode: s.mode, Risk: cmd.Allow}
	if s.o.Guard != nil && s.question == "" {
		if err := s.o.Guard(ctx, check); err != nil {
			return commandResult{}, err
		}
	}
	return s.observedExchange(ctx, cmd, until)
}

func (s *Session) observedExchange(ctx context.Context, cmd Command, until []expect.Case) (r commandResult, err error) {
	if s.o.Observe != nil {
		answer := s.question != ""
		sensitive := cmd.Sensitive || answer
		s.initialWrite = WriteReceipt{}
		defer func() {
			// Goexit may prevent the exchange from returning its receipt.
			if !r.Sent && s.initialWrite.Sent {
				s.interrupt()
				r.Command, r.WriteReceipt, r.Verdict = maskIf(cmd), s.initialWrite, Unanswered
			}
			s.emit(ctx, Event{Kind: CommandDone, Sensitive: sensitive, Attempted: r.Command != "", Sent: r.Sent, Written: r.Written,
				Bytes: len(r.Raw), Verdict: r.Verdict, Failure: failure.Primary(err), Duration: r.Duration, Risk: cmd.Allow})
		}()
		if answer {
			defer func() {
				if r.Sent {
					s.emit(ctx, Event{Kind: ReplySent, Sensitive: true, Sent: true})
				}
			}()
		}
		s.emit(ctx, Event{Kind: CommandStart, Sensitive: sensitive, Risk: cmd.Allow})
	}
	if err := ctx.Err(); err != nil {
		return commandResult{}, classify("terminal: command", err)
	}
	return s.exchange(ctx, cmd, until)
}
