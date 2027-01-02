package connector_test

import (
	"context"
	"runtime"
	"slices"
	"testing"

	"github.com/gatework/net-connector/connector"
	"github.com/gatework/net-connector/connectortest"
	"github.com/gatework/netops/v2/failure"
)

func TestReviewedSaveRegistrationInterrupted(t *testing.T) {
	t.Parallel()
	script := append(slices.Clone(h3cLogin), reply("display clock\n", "12:35 UTC\r\n<core-1>"), connectortest.Hangup("quit\n"))
	var result connector.Event
	d := hooked(t, script, func(_ context.Context, e connector.Event) {
		if e.Op == connector.OpSave && e.Kind == connector.OperationFinished {
			result = e
		}
	})
	ctx := t.Context()
	s, err := d.Dial(ctx, dev("h3c"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	digest, err := connector.SaveDigest(s.Driver())
	if err != nil {
		t.Fatal(err)
	}
	interruptedCall(t, func() error {
		_, err := s.SaveReviewed(ctx, digest, func(context.Context) error {
			runtime.Goexit()
			return nil
		})
		return err
	})
	if result.Code != failure.CodeInternal || !result.Save || result.Confirmed ||
		result.Accepted+result.Rejected+result.Unanswered != 0 {
		t.Fatalf("interrupted registration: %+v", result)
	}
	if text, err := s.Show(ctx, "display clock"); err != nil || text != "12:35 UTC" {
		t.Fatalf("next operation: %q, %v", text, err)
	}
}

func TestStandaloneSaveIntent(t *testing.T) {
	t.Parallel()
	save := reply("save force\n", "Saved the current configuration to mainboard device successfully.\r\n<core-1>")
	script := append(slices.Clone(h3cLogin), save, save, connectortest.Hangup("quit\n"))
	var checks []connector.Phase
	var events []connector.EventKind
	d := hooked(t, script, func(_ context.Context, e connector.Event) {
		if e.Op == connector.OpSave && (e.Kind == connector.OperationStarted || e.Kind == connector.OperationFinished) {
			events = append(events, e.Kind)
			if !e.Save {
				t.Errorf("save intent missing on %s", e.Kind)
			}
		}
	}, func(_ context.Context, c connector.Check) error {
		if c.Op == connector.OpSave {
			checks = append(checks, c.Phase)
			if !c.Save || !c.Write {
				t.Errorf("save intent missing on %s", c.Phase)
			}
		}
		return nil
	})
	registered := 0
	op, closeErr := d.Open(t.Context(), dev("h3c"), func(ctx context.Context, s *connector.Session) error {
		digest, err := connector.SaveDigest(s.Driver())
		if err != nil {
			return err
		}
		if err := s.CheckSave(ctx, digest); err != nil {
			return err
		}
		if r, err := s.SaveReviewed(ctx, digest, func(context.Context) error {
			registered++
			return nil
		}); err != nil || !r.Confirmed {
			t.Fatalf("reviewed save = %+v, %v", r, err)
		}
		if r, err := s.Save(ctx); err != nil || !r.Confirmed {
			t.Fatalf("save = %+v, %v", r, err)
		}
		return nil
	})
	if op != nil || closeErr != nil || registered != 1 {
		t.Fatalf("operation = %v, close = %v, registered = %d", op, closeErr, registered)
	}
	want := []connector.Phase{
		connector.CheckOperation, connector.CheckPlan,
		connector.CheckOperation, connector.CheckPlan, connector.CheckSend,
		connector.CheckOperation, connector.CheckPlan, connector.CheckSend,
	}
	if !slices.Equal(checks, want) || !slices.Equal(events, []connector.EventKind{
		connector.OperationStarted, connector.OperationFinished, connector.OperationStarted, connector.OperationFinished,
	}) {
		t.Fatalf("checks = %v, events = %v", checks, events)
	}
}
