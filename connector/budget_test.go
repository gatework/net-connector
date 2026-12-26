package connector_test

import (
	"context"
	"testing"

	"github.com/gatework/net-connector/connector"
	"github.com/gatework/netops/budget"
	"github.com/gatework/netops/failure"
)

func TestCollectionBudget(t *testing.T) {
	script := []step{
		send("<ac-1>"),
		reply("screen-length disable\n", "screen-length disable\r\n<ac-1>"),
		reply("display wlan client\n", "display wlan client\r\nTotal number of clients: 0\r\n<ac-1>"),
	}
	err := open(t, "h3c_wireless", script, func(ctx context.Context, s *connector.Session) error {
		b, err := budget.New(budget.Limits{Device: 2048})
		if err != nil {
			return err
		}
		ctx = budget.WithContext(ctx, b)
		got, err := s.Collect(ctx, []string{"display wlan client"})
		if err != nil || len(got.Outputs) != 1 {
			t.Fatalf("first capture: %v", err)
		}
		left := b.Remaining(s.Device().Mgmt)
		if left != 2048-int64(len(got.Outputs[0].Raw)) || left == 2048 {
			t.Fatalf("missing debit: %d", left)
		}
		if err = b.Charge(ctx, s.Device().Mgmt, left); err != nil {
			return err
		}
		got, err = s.Collect(ctx, []string{"display wlan client"})
		if code(err) != failure.CodeLimit || len(got.Outputs) != 0 {
			t.Fatalf("exhausted budget sent another command: %v", err)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}
