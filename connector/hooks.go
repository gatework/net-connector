package connector

import (
	"context"
	"sync/atomic"
	"time"

	"github.com/gatework/net-connector/terminal"
	"github.com/gatework/net-connector/transport"
	"github.com/gatework/netops/v2/cache"
	"github.com/gatework/netops/v2/failure"
)

// OpKind names a session operation in hooks.
type OpKind string

// Operations exposed through policy checks and observations.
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

// Phase separates a prospective decision from a check immediately before a send.
type Phase string

// Policy phases. CheckPlan runs once per known command and never authorizes a future send.
const (
	CheckOperation Phase = "operation"
	CheckReady     Phase = "ready"
	CheckPlan      Phase = "plan"
	CheckSend      Phase = "send"
)

// Check is an immutable snapshot. Only policies see command text. Neither
// credentials nor automatic replies are business commands.
type Check struct {
	SessionID, CorrelationID string
	OperationID, ParentID    uint64
	Phase                    Phase
	Op                       OpKind
	DeviceID, Platform       string
	Role                     string
	Writable                 bool
	Write                    bool
	Mode                     terminal.Mode
	Risk                     terminal.Risk
	Text                     string
	Sensitive                bool
	Step                     int
	Via                      Via
	Save                     bool
}

// Policy may veto a request. Implementations must be safe across sessions,
// honor ctx cancellation and never call back into the session.
type Policy func(context.Context, Check) error

// Observer receives synchronous metadata. Return promptly, never wait on
// the session and support concurrent notifications, including refused calls.
type Observer func(context.Context, Event)

// EventKind identifies a lifecycle event.
type EventKind string

// Event kinds are independent of vendor syntax and device output.
const (
	OperationStarted  EventKind = "operation_started"
	OperationFinished EventKind = "operation_finished"
	SlotWaiting       EventKind = "slot_waiting"
	SlotAcquired      EventKind = "slot_acquired"
	SlotReleased      EventKind = "slot_released"
	TransportEvent    EventKind = "transport"
	TerminalEvent     EventKind = "terminal"
	RoleChanged       EventKind = "role_changed"
	IdentityChecked   EventKind = "identity_checked"
	PolicyDenied      EventKind = "policy_denied"
	SessionReady      EventKind = "session_ready"
	SessionClosing    EventKind = "session_closing"
	LogoutFinished    EventKind = "logout_finished"
	SessionClosed     EventKind = "session_closed"
	TransferReserved  EventKind = "transfer_reserved"
	TransferStarted   EventKind = "transfer_started"
	TransferWaiting   EventKind = "transfer_waiting"
	TransferFinished  EventKind = "transfer_finished"
)

// Event contains only bounded metadata and opaque correlation identifiers.
// It never contains a session, command, error, receipt, device or raw response.
type Event struct {
	Identity                        cache.IdentityStatus
	SessionID, CorrelationID        string
	Step                            int
	Sequence, OperationID, ParentID uint64
	Kind                            EventKind
	Op                              OpKind
	Phase                           Phase
	Terminal                        terminal.Event
	Transport                       transport.Event
	Code                            failure.Code
	Reason                          string
	Role                            string
	Duration                        time.Duration
	Writable, Confirmed, Pending    bool
	Via                             Via
	Save                            bool
	Accepted, Rejected, Unanswered  int
	FailedSteps                     int
}

type lifecycle struct {
	id                   string
	operations, sequence atomic.Uint64
	policies             []Policy
	observe              Observer
}

// operation lives only for a call, including its nested procedures. The
// terminal receives the same context, even in expect's response handlers.
type operation struct {
	beforeSend                     func(context.Context) error
	callback                       *callbackContext
	proof                          *CommitProof
	id                             uint64
	parent                         *operation
	kind                           OpKind
	started                        time.Time
	write                          bool
	step                           int
	via                            Via
	save, confirmed, pending       bool
	attempted                      bool
	accepted, rejected, unanswered int
	failedSteps                    int
	interrupted                    atomic.Bool
}

// Keep an instrumented context opaque when formatted.
func (op *operation) String() string { return string(op.kind) }

func (op *operation) parentID() uint64 {
	// Previews share the owner's ID, including nested procedure reviews.
	for parent := op.parent; parent != nil; parent = parent.parent {
		if parent.id != op.id {
			return parent.id
		}
	}
	return 0
}

// Goexit unwinds deferred completions with zero return values.
func (op *operation) interrupt() {
	for active := op; active != nil; active = active.parent {
		active.interrupted.Store(true)
	}
}

type operationKey struct{}

func current(ctx context.Context) *operation {
	op, _ := ctx.Value(operationKey{}).(*operation)
	return op
}

func (s *Session) start(ctx context.Context, kind OpKind) context.Context {
	op := &operation{kind: kind}
	if parent := current(ctx); parent != nil {
		op.parent, op.via, op.save = parent, parent.via, parent.save
	}
	return s.begin(ctx, op)
}

func (s *Session) begin(ctx context.Context, op *operation) context.Context {
	op.id, op.started = s.life.operations.Add(1), s.now()
	if s.instrumented() {
		op.callback = newCallbackContext(ctx)
	}
	ctx = context.WithValue(ctx, operationKey{}, op)
	s.emit(ctx, Event{Kind: OperationStarted})
	return ctx
}

func (s *Session) finish(ctx context.Context, err error) {
	op := current(ctx)
	if s.candidatePlatform && op.attempted {
		// A completion observer can itself exit before the caller receives
		// the handle or receipt. Settle ownership before releasing the flight.
		defer s.settleCandidate(op, err)
	}
	if s.life.observe == nil {
		return
	}
	ev := outcome(OperationFinished, err)
	if op.interrupted.Load() && err == nil {
		ev.Code = failure.CodeInternal
	}
	ev.Duration = s.now().Sub(op.started)
	ev.Accepted, ev.Rejected, ev.Unanswered = op.accepted, op.rejected, op.unanswered
	ev.Confirmed, ev.Pending = op.confirmed, op.pending
	ev.FailedSteps = op.failedSteps
	s.emit(ctx, ev)
}

func outcome(kind EventKind, err error) Event {
	ev := Event{Kind: kind, Code: failure.Primary(err)}
	// Neither third-party errors nor script-defined signature names are trusted.
	switch r := failure.Reason(err); r {
	case "output_budget", "procedure_changed", "vetoed", "identity_mismatch", "ha_backup", "ha_fault", "ha_passive", "ha_standby", "ha_suspended", "ha_non-functional", "ha_unknown",
		"config_truncated", "desynced", "no_success_evidence", "login_failed", "account_locked", "enable_failed", "password_expired",
		"not_read_only", "no_path", "unexpected_mode", "input_changed", "candidate_closed", "candidate_open", "candidate_control", "candidate_isolation", "candidate_edit", "candidate_discard_only", "invalid_commit_proof", "commit_mismatch", "confirmed_commit", "unanswered_question", "disruptive_question",
		"destination_mismatch", "receipt_mismatch", "size_mismatch", "digest_mismatch", "not_received", "per_device_limit", "connection_limit", "closing", "policy_panic":
		ev.Reason = r
	}
	if ev.Code != failure.CodeUnset && !ev.Code.Valid() {
		ev.Code = failure.CodeInternal
	}
	return ev
}

func (s *Session) emit(ctx context.Context, ev Event) {
	if s.life.observe == nil {
		return
	}
	op := current(ctx)
	ev.Sequence = s.life.sequence.Add(1)
	ev.SessionID, ev.CorrelationID = s.life.id, correlationID(ctx)
	if op != nil {
		ev.Op, ev.OperationID, ev.ParentID = op.kind, op.id, op.parentID()
		ev.Via, ev.Save = op.via, op.save
	}
	returned := false
	defer func() {
		if recover() != nil {
			s.log.WarnContext(callbackFor(ctx), "connector: observer panic")
		} else if !returned {
			op.interrupt()
		}
	}()
	s.life.observe(callbackFor(ctx), ev)
	returned = true
}

func (s *Session) terminalEvent(ctx context.Context, fact terminal.Event) {
	if op := current(ctx); op != nil && fact.Kind == terminal.CommandDone && fact.Attempted {
		op.attempted = true
		switch fact.Verdict {
		case terminal.Accepted:
			op.accepted++
		case terminal.Rejected:
			op.rejected++
		case terminal.Unanswered:
			op.unanswered++
		}
	}
	s.emit(ctx, Event{Kind: TerminalEvent, Terminal: fact, Step: fact.Step, Code: fact.Failure})
}

func (s *Session) trace(ctx context.Context) context.Context {
	if s.life.observe == nil {
		return ctx
	}
	return transport.WithTrace(ctx, func(ctx context.Context, ev transport.Event) {
		s.emit(ctx, Event{Kind: TransportEvent, Transport: ev, Code: ev.Code})
	})
}

func (s *Session) check(ctx context.Context, c Check) error {
	if len(s.life.policies) == 0 {
		return s.allowed(ctx, current(ctx).write)
	}
	return s.checkWith(ctx, callbackFor(ctx), c)
}

func (s *Session) checkWith(ctx, filtered context.Context, c Check) error {
	op := current(ctx)
	c.SessionID, c.OperationID, c.ParentID, c.CorrelationID = s.life.id, op.id, op.parentID(), correlationID(ctx)
	c.DeviceID, c.Platform = s.dev.ID, s.dev.Platform
	state := s.State()
	c.Role, c.Writable = safeRole(state.Role), state.Writable && s.identity == cache.IdentityMatched
	c.Op, c.Write, c.Via, c.Save = op.kind, op.write, op.via, op.save
	if err := s.allowed(ctx, c.Write); err != nil {
		return err
	}
	for _, p := range s.life.policies {
		if err := op.callPolicy(filtered, p, c); err != nil {
			ev := outcome(PolicyDenied, err)
			ev.Phase, ev.Step = c.Phase, c.Step
			s.emit(ctx, ev)
			return err
		}
		if err := s.allowed(ctx, c.Write); err != nil {
			return err
		}
	}
	return nil
}

func (op *operation) callPolicy(ctx context.Context, p Policy, c Check) (err error) {
	returned := false
	defer func() {
		if recover() != nil {
			err = failure.New(failure.CodeInternal, "connector: policy").Because("policy_panic")
		} else if !returned {
			op.interrupt()
		}
	}()
	err = p(ctx, c)
	returned = true
	if err == nil {
		return nil
	}
	code := failure.Primary(err)
	if !code.Valid() || code == failure.CodeInternal {
		code = failure.CodeInvalid
	}
	return failure.Wrap(code, "connector: policy", err).Because("vetoed")
}

func (s *Session) guard(ctx context.Context, cmd terminal.CommandCheck) error {
	op := current(ctx)
	if cmd.Step > 0 {
		op.step = cmd.Step
	} else {
		op.step++
	}
	if err := s.check(ctx, Check{Phase: CheckSend, Step: op.step, Text: cmd.Text, Sensitive: cmd.Sensitive, Mode: cmd.Mode, Risk: cmd.Risk}); err != nil {
		return err
	}
	if fn := op.beforeSend; fn != nil {
		op.beforeSend = nil
		returned := false
		defer func() {
			if !returned {
				op.interrupt()
			}
		}()
		err := fn(ctx)
		returned = true
		if err != nil {
			return failure.Wrap(failure.Primary(err), "connector: register save", err)
		}
		return s.allowed(ctx, op.write)
	}
	return nil
}
