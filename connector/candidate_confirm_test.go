package connector_test

import (
	"context"
	"net/netip"
	"testing"
	"time"

	"github.com/gatework/net-connector/connector"
	"github.com/gatework/net-connector/connectortest"
	"github.com/gatework/net-connector/driver"
	"github.com/gatework/net-connector/terminal"
	"github.com/gatework/net-connector/vendors/juniper"
	"github.com/gatework/netops/v2/device"
	"github.com/gatework/netops/v2/failure"
)

// revisionDriver is synthetic. Its transcript resembles Junos but its server
// issues a unique revision and accepts an atomic conditional confirmation.
type revisionDriver struct{ juniper.Junos }

func (revisionDriver) Platform() string { return "revision_test" }

func (d revisionDriver) CommitProcedure(body []string, _ driver.CommitOptions) (terminal.Procedure, error) {
	p, err := d.Junos.CommitProcedure(body, driver.CommitOptions{})
	if err != nil {
		return terminal.Procedure{}, err
	}
	return timedRevision(p), nil
}

func (d revisionDriver) CommitCandidate(_ driver.CommitOptions) (terminal.Procedure, error) {
	p, err := d.Junos.CommitCandidate(driver.CommitOptions{})
	if err != nil {
		return terminal.Procedure{}, err
	}
	return timedRevision(p), nil
}

func timedRevision(p terminal.Procedure) terminal.Procedure {
	idx := len(p.Steps) - 2
	p.Steps[idx].Text = "commit confirmed 5"
	p.Evidence[idx] = terminal.StepEvidence{Success: []terminal.Signature{terminal.Sig("commit_pending", `(?m)^commit confirmed will be automatically rolled back in (?P<minutes>[1-9]\d*) minutes unless confirmed\ncommit complete revision (?P<commit_id>R[0-9]+)$`)}}
	return p
}

func (revisionDriver) ConfirmProcedure(id string) (terminal.Procedure, error) {
	return terminal.Procedure{Name: "confirm_revision", Steps: []terminal.Command{{Text: "confirm revision " + id}},
		Success: []terminal.Signature{terminal.Sig("commit_ok", `(?m)^confirmed revision (?P<commit_id>R[0-9]+)$`)}}, nil
}

func revisionDevice() device.Device {
	target := dev("revision_test")
	target.Name = "mx1"
	return target
}
func revisionOptions(t *testing.T, scripts ...[]step) connector.Options {
	t.Helper()
	o := options(t, connectortest.NewDialer(t, scripts...))
	reg, err := driver.NewRegistry(revisionDriver{juniper.New()})
	if err != nil {
		t.Fatal(err)
	}
	o.Registry = reg
	return o
}

func TestRevisionConfirmationAcrossSessions(t *testing.T) {
	t.Parallel()
	const logout = "exit\n"
	script := junos(configureExclusive, reply("run show system commit\n", junosCurrent+junosConfig),
		reply(junosLine+"\n", junosConfig), commitCheck, commitConfirmed5, exitConfig, connectortest.Hangup(logout))
	second := junos(reply("confirm revision R42\n", "confirmed revision R42"+junosOp), connectortest.Hangup(logout))
	o := revisionOptions(t, script, second)
	d, err := connector.NewDialer(o)
	if err != nil {
		t.Fatal(err)
	}
	var proof connector.CommitProof
	op, closeErr := d.Open(t.Context(), revisionDevice(), func(ctx context.Context, s *connector.Session) error {
		rec, err := s.Commit(ctx, []string{junosLine}, driver.CommitOptions{Confirm: 5})
		if err != nil {
			return err
		}
		var ok bool
		proof, ok = s.PendingProof()
		if !ok || proof.CommitID != "R42" || !proof.Deadline.Equal(rec.Deadline) {
			t.Fatalf("proof: %+v", proof)
		}
		other := proof
		other.CommitID = "R43"
		if _, err := s.ConfirmCommit(ctx, other); failure.Reason(err) != "commit_mismatch" {
			t.Fatalf("other revision: %v", err)
		}
		return nil
	})
	if op != nil || closeErr != nil {
		t.Fatal(op, closeErr)
	}
	op, closeErr = d.Open(t.Context(), revisionDevice(), func(ctx context.Context, s *connector.Session) error {
		for _, alter := range []func(*connector.CommitProof){
			func(p *connector.CommitProof) { p.DeviceID = "other" },
			func(p *connector.CommitProof) { p.Platform = "other" },
			func(p *connector.CommitProof) { p.Host = "other" },
			func(p *connector.CommitProof) { p.Mgmt = netip.MustParseAddr("192.0.2.77") },
			func(p *connector.CommitProof) { p.CommitID = "" },
			func(p *connector.CommitProof) { p.Deadline = time.Now().Add(-time.Minute) },
		} {
			wrong := proof
			alter(&wrong)
			if _, err := s.ConfirmCommit(ctx, wrong); err == nil {
				t.Errorf("invalid proof accepted: %+v", wrong)
			}
		}
		rec, err := s.ConfirmCommit(ctx, proof)
		if err == nil && rec.Evidence != "commit_ok" {
			t.Fatalf("confirmation: %+v", rec)
		}
		return err
	})
	if op != nil || closeErr != nil {
		t.Fatal(op, closeErr)
	}
}

func TestConfirmationRechecksProofAtSend(t *testing.T) {
	t.Parallel()
	for _, phase := range []connector.Phase{connector.CheckPlan, connector.CheckSend} {
		t.Run(string(phase), func(t *testing.T) {
			t.Parallel()
			now := time.Now()
			o := revisionOptions(t, junos(connectortest.Hangup("exit\n")))
			o.Now = func() time.Time { return now }
			o.Policies = []connector.Policy{func(_ context.Context, c connector.Check) error {
				if c.Op == connector.OpConfirm && c.Phase == phase {
					now = now.Add(2 * time.Minute)
				}
				return nil
			}}
			d, err := connector.NewDialer(o)
			if err != nil {
				t.Fatal(err)
			}
			dev := revisionDevice()
			proof := connector.CommitProof{DeviceID: dev.ID, Platform: dev.Platform, Host: dev.Name, Mgmt: dev.Mgmt, CommitID: "R42", Deadline: now.Add(time.Minute)}
			op, closeErr := d.Open(t.Context(), dev, func(ctx context.Context, s *connector.Session) error {
				rec, err := s.ConfirmCommit(ctx, proof)
				if failure.Reason(err) != "invalid_commit_proof" || len(rec.Responses) != 0 {
					t.Fatalf("confirmation after expiry = %v, %v", rec, err)
				}
				return nil
			})
			if op != nil || closeErr != nil {
				t.Fatal(op, closeErr)
			}
		})
	}
}

func TestConfirmationRequiresMatchingReceipt(t *testing.T) {
	t.Parallel()
	script := junos(configureExclusive, reply("run show system commit\n", junosCurrent+junosConfig),
		reply(junosLine+"\n", junosConfig), commitCheck, commitConfirmed5, exitConfig,
		reply("confirm revision R42\n", "confirmed revision R43"+junosOp), connectortest.Hangup("exit\n"))
	d, err := connector.NewDialer(revisionOptions(t, script))
	if err != nil {
		t.Fatal(err)
	}
	op, closeErr := d.Open(t.Context(), revisionDevice(), func(ctx context.Context, s *connector.Session) error {
		if _, err := s.Commit(ctx, []string{junosLine}, driver.CommitOptions{Confirm: 5}); err != nil {
			return err
		}
		proof, ok := s.PendingProof()
		if !ok {
			t.Fatal("missing proof")
		}
		rec, err := s.ConfirmCommit(ctx, proof)
		if failure.Reason(err) != "commit_mismatch" || rec.Evidence != "" || len(rec.Responses) != 1 {
			t.Fatalf("wrong revision = %v, %v", rec, err)
		}
		if _, ok := s.PendingProof(); !ok {
			t.Fatal("wrong revision cleared pending proof")
		}
		return nil
	})
	if op != nil || closeErr != nil {
		t.Fatal(op, closeErr)
	}
}
