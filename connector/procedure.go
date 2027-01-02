package connector

import (
	"context"

	"github.com/gatework/net-connector/driver"
	"github.com/gatework/net-connector/terminal"
	"github.com/gatework/netops/v2/failure"
)

// A reviewed procedure is private to this call. The execution path takes
// the exact snapshot, never a re-created command or a redacted fingerprint.
type procedurePlan struct {
	kind      OpKind
	write     bool
	procedure terminal.ProcedurePlan
}

func (s *Session) compileProcedure(p terminal.Procedure) (terminal.ProcedurePlan, error) {
	plan, err := p.Compile()
	if err != nil {
		return terminal.ProcedurePlan{}, failure.Wrap(failure.CodeInvalid, "connector: procedure", err)
	}
	if err := s.t.ValidateProcedurePlan(plan); err != nil {
		return terminal.ProcedurePlan{}, err
	}
	return plan, nil
}

func (s *Session) prepareProcedure(ctx context.Context, kind OpKind, p terminal.Procedure, write bool) (*procedurePlan, error) {
	plan, err := s.compileProcedure(p)
	if err != nil {
		return nil, err
	}
	return s.reviewProcedure(ctx, kind, plan, write)
}

func (s *Session) reviewProcedure(ctx context.Context, kind OpKind, plan terminal.ProcedurePlan, write bool) (*procedurePlan, error) {
	ctx = reviewContext(ctx, kind, write)
	if err := s.check(ctx, Check{Phase: CheckOperation}); err != nil {
		return nil, err
	}
	if err := s.reviewChecks(ctx, plan); err != nil {
		return nil, err
	}
	return &procedurePlan{kind, write, plan}, nil
}

type executeProcedure func(context.Context, terminal.ProcedurePlan) (terminal.Receipt, error)

// Candidate lifecycle operations always use the same checked execution
// path as ordinary commits, including admission, policy and receipts.
func (s *Session) candidateProcedure(ctx context.Context, kind OpKind, p terminal.Procedure, execute executeProcedure) (terminal.Receipt, error) {
	plan, err := s.prepareProcedure(ctx, kind, p, true)
	if err != nil {
		return terminal.Receipt{}, err
	}
	return s.runProcedure(ctx, plan, execute)
}

func (s *Session) runProcedure(ctx context.Context, plan *procedurePlan, execute executeProcedure) (terminal.Receipt, error) {
	var rec terminal.Receipt
	err := s.perform(ctx, plan.kind, plan.write, func(ctx context.Context) error {
		var err error
		rec, err = execute(ctx, plan.procedure)
		op := current(ctx)
		// A later cleanup failure does not invalidate positive evidence.
		// Exports additionally require a matching destination.
		op.confirmed = rec.Evidence != "" && (plan.kind != OpExport || err == nil)
		op.pending = !rec.Deadline.IsZero()
		return err
	})
	return rec, err
}

func (s *Session) executeStage(ctx context.Context, plan *procedurePlan) (StageResult, error) {
	rec, err := s.runProcedure(ctx, plan, s.t.ExecutePlan)
	return stageOf(rec, err), err
}

func (s *Session) planCheckpoint(ctx context.Context, kind OpKind, name string) (*procedurePlan, error) {
	cp, ok := driver.As[driver.Checkpointer](s.drv)
	if !ok {
		return nil, failure.New(failure.CodeUnsupported, "connector: checkpoint")
	}
	build := cp.CheckpointProcedure
	if kind == OpRollback {
		build = cp.RollbackProcedure
	}
	p, err := build(name)
	if err != nil {
		return nil, failure.Wrap(failure.CodeInvalid, "connector: checkpoint", err)
	}
	return s.prepareProcedure(ctx, kind, p, true)
}

func (s *Session) checkpoint(ctx context.Context, kind OpKind, name string) error {
	plan, err := s.planCheckpoint(ctx, kind, name)
	if err != nil {
		return err
	}
	_, err = s.executeStage(ctx, plan)
	return err
}
