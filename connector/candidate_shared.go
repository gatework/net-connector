package connector

import (
	"context"
	"slices"

	"github.com/gatework/net-connector/driver"
	"github.com/gatework/net-connector/terminal"
	"github.com/gatework/netops/v2/change"
	"github.com/gatework/netops/v2/failure"
)

// OpSharedLock reports one device-side lock transition. Lock parameters
// are deliberately absent from policy and observer data.
const OpSharedLock OpKind = "shared_lock"

func (s *Session) lockCommands(actions []driver.SharedLock) ([]terminal.Command, error) {
	locks, ok := driver.As[driver.SharedLocker](s.drv)
	if !ok {
		return nil, failure.New(failure.CodeUnsupported, "connector: shared lock")
	}
	if len(actions) == 0 {
		return nil, failure.New(failure.CodeInvalid, "connector: shared lock")
	}
	commands := make([]terminal.Command, len(actions))
	for i, action := range actions {
		cmd, err := locks.SharedLockCommand(action)
		if err != nil {
			return nil, failure.Wrap(failure.CodeInvalid, "connector: shared lock", err)
		}
		cmd.Sensitive = true
		commands[i] = cmd.Clone()
	}
	return commands, nil
}

// PreflightSharedLocks checks the exact lock and release requests before
// acquiring either lock. It reserves no resources.
func (s *Session) PreflightSharedLocks(ctx context.Context, actions []driver.SharedLock) (err error) {
	actions = slices.Clone(actions)
	ctx, done, err := s.acquire(ctx, OpPreflight, false)
	if err != nil {
		return err
	}
	defer func() { done(err) }()
	return s.op(ctx, OpPreflight, nil, true, func(ctx context.Context) error {
		commands, err := s.lockCommands(actions)
		if err != nil {
			return err
		}
		return s.reviewSeparate(ctx, OpSharedLock, commandList{steps: commands})
	})
}

// LockShared executes a single lock action. A successful command does not
// prove ownership. Read the device's listing and match the private token.
func (s *Session) LockShared(ctx context.Context, action driver.SharedLock) (err error) {
	ctx, done, err := s.acquire(ctx, OpSharedLock, false)
	if err != nil {
		return err
	}
	defer func() { done(err) }()
	cmds, err := s.lockCommands([]driver.SharedLock{action})
	if err != nil {
		return err
	}
	return s.op(ctx, OpSharedLock, cmds, true, func(ctx context.Context) error {
		r, err := s.t.Run(ctx, cmds[0])
		if err != nil {
			return err
		}
		if !r.OK() {
			return rejected("connector: shared lock", r)
		}
		return nil
	})
}

func (s *Session) sharedProcedure(ctx context.Context, lines []change.Command) (terminal.Procedure, error) {
	if err := s.allowed(ctx, true); err != nil {
		return terminal.Procedure{}, err
	}
	if err := s.checkCommitOptions(driver.CommitOptions{}); err != nil {
		return terminal.Procedure{}, err
	}
	cm, ok := driver.As[driver.Committer](s.drv)
	if !ok {
		return terminal.Procedure{}, failure.New(failure.CodeUnsupported, "connector: shared commit")
	}
	body := make([]string, len(lines))
	for i, l := range lines {
		if l.Sensitive {
			return terminal.Procedure{}, failure.New(failure.CodeUnsupported, "connector: shared commit").Because("sensitive_commit")
		}
		body[i] = l.Text
	}
	if err := s.checkEdits(body, true); err != nil {
		return terminal.Procedure{}, err
	}
	p, err := cm.CommitProcedure(body, driver.CommitOptions{})
	if err != nil {
		return terminal.Procedure{}, failure.Wrap(failure.CodeInvalid, "connector: shared commit", err)
	}
	return p, nil
}

// PreflightSharedCommit validates edits and all generated procedure steps
// before the application takes ownership of the shared candidate.
func (s *Session) PreflightSharedCommit(ctx context.Context, lines []change.Command) (err error) {
	lines = slices.Clone(lines)
	ctx, done, err := s.acquire(ctx, OpPreflight, false)
	if err != nil {
		return err
	}
	defer func() { done(err) }()
	return s.op(ctx, OpPreflight, nil, true, func(ctx context.Context) error {
		p, err := s.sharedProcedure(ctx, lines)
		if err != nil {
			return err
		}
		_, err = s.prepareProcedure(ctx, OpCommit, p, true)
		return err
	})
}

// CommitShared writes a persistent, shared candidate. The caller must
// already own the configuration and commit locks and verify the reviewed
// running state under both locks. Failure may leave staged edits on device.
// Never replay or discard those edits automatically.
func (s *Session) CommitShared(ctx context.Context, lines []change.Command) (rec terminal.Receipt, err error) {
	lines = slices.Clone(lines)
	ctx, done, err := s.acquire(ctx, OpCommit, false)
	if err != nil {
		return terminal.Receipt{}, err
	}
	defer func() { done(err) }()
	p, err := s.sharedProcedure(ctx, lines)
	if err != nil {
		return terminal.Receipt{}, err
	}
	return s.runCommit(ctx, p, driver.CommitOptions{})
}
