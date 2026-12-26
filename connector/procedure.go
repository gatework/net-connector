package connector

import (
	"context"
	"maps"
	"slices"

	"github.com/gatework/net-connector/driver"
	"github.com/gatework/net-connector/terminal"
	"github.com/gatework/netops/failure"
)

// A reviewed procedure is private to this call. The execution path takes
// the exact snapshot, never a re-created command or a redacted fingerprint.
type procedurePlan struct {
	kind      OpKind
	write     bool
	procedure terminal.Procedure
}

func freeze(p terminal.Procedure) terminal.Procedure {
	p.Steps = slices.Clone(p.Steps)
	for i := range p.Steps {
		p.Steps[i] = p.Steps[i].Clone()
	}
	p.Success = slices.Clone(p.Success)
	p.Failure = slices.Clone(p.Failure)
	p.Evidence = maps.Clone(p.Evidence)
	for i, e := range p.Evidence {
		e.Success = slices.Clone(e.Success)
		e.Failure = slices.Clone(e.Failure)
		p.Evidence[i] = e
	}
	return p
}

func (s *Session) prepareProcedure(ctx context.Context, kind OpKind, p terminal.Procedure, write bool) (*procedurePlan, error) {
	return s.reviewProcedure(ctx, kind, freeze(p), write)
}

func (s *Session) reviewProcedure(ctx context.Context, kind OpKind, p terminal.Procedure, write bool) (*procedurePlan, error) {
	if err := p.Validate(); err != nil {
		return nil, failure.Wrap(failure.CodeInvalid, "connector: procedure", err)
	}
	if err := s.plan(reviewContext(ctx, kind, write), steps(p.Steps)); err != nil {
		return nil, err
	}
	return &procedurePlan{kind, write, p}, nil
}

type executeProcedure func(context.Context, terminal.Procedure) (terminal.Receipt, error)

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
	rec, err := s.runProcedure(ctx, plan, s.t.Execute)
	return stageOf(rec, err), err
}

func (s *Session) planSave(ctx context.Context) (*procedurePlan, error) {
	sv, ok := driver.As[driver.Saver](s.drv)
	if !ok {
		return nil, failure.New(failure.CodeUnsupported, "connector: save")
	}
	return s.prepareProcedure(ctx, OpSave, sv.SaveProcedure(), true)
}

func (s *Session) saveStage(ctx context.Context) (StageResult, error) {
	plan, err := s.planSave(ctx)
	if err != nil {
		return stageOf(terminal.Receipt{}, err), err
	}
	return s.executeStage(ctx, plan)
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
