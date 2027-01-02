package connector_test

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/gatework/net-connector/connector"
	"github.com/gatework/net-connector/connectortest"
	"github.com/gatework/netops/v2/change"
	"github.com/gatework/netops/v2/failure"
	"github.com/gatework/netops/v2/secret"
)

func TestPreflightWithoutPolicies(t *testing.T) {
	t.Parallel()
	// The only command the peer accepts after setup is a fresh query.
	dialogue := append(slices.Clone(h3cLogin), reply("display clock\n", "UTC\r\n<core-1>"))
	err := open(t, "h3c", dialogue, func(ctx context.Context, s *connector.Session) error {
		if err := s.Preflight(ctx, change.Commands("interface port1", "bad\nline"), "", true); code(err) != failure.CodeInvalid {
			t.Fatalf("invalid batch passed without a policy: %v", err)
		}
		if err := s.Preflight(ctx, change.Commands("interface port1", "description uplink"), "", true); err != nil {
			return err
		}
		if got, err := s.Show(ctx, "display clock"); err != nil || got != "UTC" {
			t.Fatalf("read after preflight = %q, %v", got, err)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestPreflightMatchesIndependentWrites(t *testing.T) {
	t.Parallel()
	for _, save := range []bool{false, true} {
		name := "without save"
		if save {
			name = "with save"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			script := append(slices.Clone(h3cLogin), connectortest.Hangup("quit\n"))
			var operations, plans int
			d := hooked(t, script, nil, func(_ context.Context, c connector.Check) error {
				if c.Op != connector.OpWrite {
					return nil
				}
				switch c.Phase {
				case connector.CheckOperation:
					operations++
				case connector.CheckPlan:
					plans++
					if !c.Save && c.Step == 1 && c.Text == "shutdown" {
						return errPolicy
					}
				case connector.CheckReady, connector.CheckSend:
					t.Errorf("preflight reached %s", c.Phase)
				}
				return nil
			})
			op, closed := d.Open(t.Context(), dev("h3c"), func(ctx context.Context, s *connector.Session) error {
				if err := s.Preflight(ctx, change.Commands("interface port1", "bad\nline"), "", save); code(err) != failure.CodeInvalid || operations != 0 || plans != 0 {
					t.Fatalf("incomplete validation before review: %v, operations=%d plans=%d", err, operations, plans)
				}
				err := s.Preflight(ctx, change.Commands("interface port1", "shutdown"), "", save)
				if !errors.Is(err, errPolicy) || operations != 2 || plans != 2 || !s.Healthy() {
					t.Errorf("unexpected preflight: %v, operations=%d plans=%d", err, operations, plans)
				}
				return nil
			})
			if op != nil || closed != nil {
				t.Fatal(op, closed)
			}
		})
	}
}

func TestPreflightCancellationBetweenWrites(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(connector.WithCorrelationID(t.Context(), "batch.17"))
	defer cancel()
	var checks []connector.Check
	policy := func(_ context.Context, c connector.Check) error {
		if c.Op == connector.OpWrite {
			checks = append(checks, c)
			if len(checks) == 3 {
				cancel()
			}
		}
		return nil
	}
	d := hooked(t, append(slices.Clone(h3cLogin), connectortest.Hangup("quit\n")), nil, policy)
	op, closed := d.Open(t.Context(), dev("h3c"), func(_ context.Context, s *connector.Session) error {
		lines := []change.Command{{Text: "private", Sensitive: true}, {Text: "second"}}
		return s.Preflight(ctx, lines, "", true)
	})
	if !errors.Is(op, context.Canceled) || closed != nil || len(checks) != 3 {
		t.Fatalf("checks=%d, operation=%v, close=%v", len(checks), op, closed)
	}
	first, plan, next := checks[0], checks[1], checks[2]
	if first.OperationID == 0 || first.CorrelationID != "batch.17" || first.Phase != connector.CheckOperation ||
		first.Text != "" || first.Step != 0 || first.Sensitive || first.Save || !first.Write || first != next {
		t.Error("independent operation checks must retain their context and carry no prior command")
	}
	first.Phase, first.Step, first.Text, first.Sensitive = connector.CheckPlan, 1, secret.Mask, true
	if plan != first {
		t.Error("first command lost its operation metadata or mask")
	}
}

func TestPreflightPreservesApplyScope(t *testing.T) {
	t.Parallel()
	script := []step{send("leaf-1# "), reply("terminal length 0\n", "leaf-1# "), reply("terminal width 511\n", "leaf-1# ")}
	script = append(script, bye(t, "cisco_nxos")...)
	type intent struct {
		op   connector.OpKind
		step int
		save bool
	}
	var got []intent
	d := hooked(t, script, nil, func(_ context.Context, c connector.Check) error {
		if c.Phase == connector.CheckPlan {
			if !c.Write {
				t.Errorf("%s lacks write intent", c.Op)
			}
			got = append(got, intent{c.Op, c.Step, c.Save})
		}
		return nil
	})
	op, closed := d.Open(t.Context(), dev("cisco_nxos"), func(ctx context.Context, s *connector.Session) error {
		set := connector.ConfigSet{Lines: change.Commands("interface Ethernet1/1", "shutdown"), Checkpoint: "before", Save: true}
		if err := s.Preflight(ctx, set.Lines, set.Checkpoint, set.Save); err != nil {
			return err
		}
		return s.PreflightApply(ctx, set)
	})
	want := []intent{
		{connector.OpWrite, 1, false}, {connector.OpWrite, 1, false}, {connector.OpCheckpoint, 1, false}, {connector.OpSave, 1, true},
		{connector.OpApply, 1, true}, {connector.OpApply, 2, true}, {connector.OpCheckpoint, 1, true}, {connector.OpSave, 1, true},
	}
	if op != nil || closed != nil || !slices.Equal(got, want) {
		t.Fatalf("checks=%v, op=%v close=%v", got, op, closed)
	}
}
