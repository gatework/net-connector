package connector_test

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/gatework/net-connector/connector"
	"github.com/gatework/net-connector/connectortest"
	"github.com/gatework/net-connector/driver"
	"github.com/gatework/net-connector/terminal"
	"github.com/gatework/net-connector/vendors/h3c"
	"github.com/gatework/netops/v2/cache"
	"github.com/gatework/netops/v2/evidence"
	"github.com/gatework/netops/v2/failure"
	"github.com/gatework/netops/v2/ops"
)

func TestReviewedSave(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		want  failure.Code
		calls int
	}{
		{"approved", failure.CodeUnset, 1},
		{"journal", failure.CodeStorage, 1},
		{"policy", failure.CodeInvalid, 0},
		{"drift", failure.CodeDrifted, 0},
		{"missing hook", failure.CodeInvalid, 0},
		{"missing digest", failure.CodeInvalid, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			v := &mutableSaver{Switch: h3c.New(), save: h3c.New().SaveProcedure()}
			digest, err := connector.SaveDigest(v)
			if err != nil || !digest.Valid() {
				t.Fatal(digest, err)
			}
			if tc.name == "drift" {
				v.save.Success[0] = terminal.Sig("changed", "other")
			}
			if tc.name == "missing digest" {
				digest = evidence.Digest("")
			}
			script := slices.Clone(h3cLogin)
			if tc.name == "approved" {
				script = append(script, reply("save force\n", "Saved the current configuration to mainboard device successfully.\r\n<core-1>"))
			}
			script = append(script, connectortest.Hangup("quit\n"))
			opts := options(t, connectortest.NewDialer(t, script))
			opts.Registry, err = driver.NewRegistry(v)
			if err != nil {
				t.Fatal(err)
			}
			var checked bool
			opts.Policies = []connector.Policy{func(_ context.Context, c connector.Check) error {
				if c.Op == connector.OpSave && c.Phase == connector.CheckSend {
					checked = true
					if tc.name == "policy" {
						return failure.New(failure.CodeInvalid, "denied")
					}
				}
				return nil
			}}
			d, err := connector.NewDialer(opts)
			if err != nil {
				t.Fatal(err)
			}
			var receipt ops.SaveReceipt
			var calls int
			storageErr := failure.New(failure.CodeStorage, "journal unavailable")
			hook := func(context.Context) error {
				calls++
				if !checked {
					t.Error("journal ran before send admission")
				}
				if tc.name == "journal" {
					return storageErr
				}
				v.save.Steps[0].Text = "other"
				return nil
			}
			if tc.name == "missing hook" {
				hook = nil
			}
			op, closeErr := d.Open(t.Context(), dev("h3c"), func(ctx context.Context, s *connector.Session) error {
				check := s.CheckSave(ctx, digest)
				if tc.name == "drift" && code(check) != failure.CodeDrifted || tc.name == "approved" && check != nil || calls != 0 {
					t.Fatalf("preflight %v, sends=%d", check, calls)
				}
				receipt, err = s.SaveReviewed(ctx, digest, hook)
				return err
			})
			attempted := tc.want == failure.CodeUnset
			if code(op) != tc.want || closeErr != nil || calls != tc.calls || receipt.Attempted != attempted || receipt.Sent != attempted || receipt.Confirmed != attempted || receipt.StartupVerified || receipt.Uncertain {
				t.Fatalf("save %+v, calls=%d, error=%v, close=%v", receipt, calls, op, closeErr)
			}
			if tc.name == "journal" && !errors.Is(op, storageErr) {
				t.Fatal("journal error lost")
			}
		})
	}
}

func TestIdentityAlwaysGuardsWrites(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		quiet bool
		want  cache.IdentityStatus
	}{
		{"", false, cache.IdentityUnavailable},
		{"core-10", false, cache.IdentityMismatch},
		{"different", true, cache.IdentityMismatch},
		{"other", false, cache.IdentityMismatch},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			script := append(slices.Clone(h3cLogin), reply("display clock\n", "12:35 UTC\r\n<core-1>"), connectortest.Hangup("quit\n"))
			opts := options(t, connectortest.NewDialer(t, script))
			opts.SuppressIdentityWarning = tc.quiet
			var observed cache.IdentityStatus
			opts.Observe = func(_ context.Context, e connector.Event) {
				if e.Kind == connector.IdentityChecked {
					observed = e.Identity
					if e.Writable {
						t.Error("identity check reported writable")
					}
				}
			}
			d, err := connector.NewDialer(opts)
			if err != nil {
				t.Fatal(err)
			}
			target := dev("h3c")
			target.Name = tc.name
			op, closeErr := d.Open(t.Context(), target, func(ctx context.Context, s *connector.Session) error {
				if s.Identity() != tc.want || observed != tc.want {
					t.Errorf("session %s, event %s", s.Identity(), observed)
				}
				if _, err := s.Show(ctx, "display clock"); err != nil {
					return err
				}
				receipt, err := s.Save(ctx)
				if receipt != (ops.SaveReceipt{}) {
					t.Error(receipt)
				}
				return err
			})
			if code(op) != failure.CodeDrifted || closeErr != nil {
				t.Fatal(op, closeErr)
			}
		})
	}
}
