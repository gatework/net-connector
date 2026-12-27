package connector_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gatework/net-connector/connector"
	"github.com/gatework/net-connector/connectortest"
	"github.com/gatework/net-connector/driver"
	"github.com/gatework/net-connector/terminal"
	"github.com/gatework/netops/v2/change"
	"github.com/gatework/netops/v2/failure"
	"github.com/gatework/netops/v2/secret"
)

// journal records hook calls in order.
type journal struct {
	mu   sync.Mutex
	seen []string
}

func (j *journal) add(s string) {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.seen = append(j.seen, s)
}

func (j *journal) get() []string {
	j.mu.Lock()
	defer j.mu.Unlock()
	return append([]string(nil), j.seen...)
}

func (j *journal) observe(_ context.Context, e connector.Event) {
	if e.Kind == connector.OperationFinished {
		j.add("audit:after:" + string(e.Op) + ":" + string(e.Code) + ":" + e.Reason)
	}
}

var errPolicy = errors.New("change window closed")

func hooked(t *testing.T, script []step, observer connector.Observer, policies ...connector.Policy) *connector.Dialer {
	t.Helper()
	o := options(t, connectortest.NewDialer(t, script))
	o.Observe, o.Policies = observer, policies
	d, err := connector.NewDialer(o)
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func TestObserverMetadataAndContext(t *testing.T) {
	t.Parallel()
	type marker struct{}
	ctx := connector.WithCorrelationID(context.WithValue(t.Context(), marker{}, "private"), "trace")
	var seen []connector.Event
	observer := func(ctx context.Context, e connector.Event) {
		if ctx.Value(marker{}) != nil || e.CorrelationID != "trace" {
			t.Error("unexpected hook context or correlation")
		}
		seen = append(seen, e)
	}
	d := hooked(t, iosExport("19"), observer)
	op, closeErr := d.Open(ctx, dev("cisco_ios"), func(ctx context.Context, s *connector.Session) error {
		r, err := s.Export(ctx, driver.Export{Server: "192.0.2.9", File: "sw1-1.cfg"})
		if r.Evidence != "file_sent" || r.Values["bytes"] != "19" || len(r.Responses) != 1 || len(r.Responses[0].Answered) != 2 {
			t.Errorf("missing evidence %+v", r)
		}
		return err
	})
	if op != nil || closeErr != nil {
		t.Fatal(op, closeErr)
	}
	if len(seen) == 0 || seen[len(seen)-1].Kind != connector.SessionClosed {
		t.Fatal("missing close")
	}
	opened := map[uint64]bool{}
	var replies int
	for i, e := range seen {
		if e.Sequence != uint64(i+1) || e.SessionID == "" || e.SessionID != seen[0].SessionID {
			t.Fatalf("sequence %d: %+v", i, e)
		}
		if e.Kind == connector.OperationStarted {
			opened[e.OperationID] = true
		}
		if e.Kind == connector.OperationFinished {
			if !opened[e.OperationID] {
				t.Error("unmatched completion")
			}
			if e.Op == connector.OpExport && !e.Confirmed {
				t.Error("missing confirmation")
			}
			delete(opened, e.OperationID)
		}
		if e.Terminal.Kind == terminal.ReplySent {
			replies++
		}
	}
	if len(opened) != 0 || replies != 2 {
		t.Fatalf("open=%v replies=%d", opened, replies)
	}
	out := fmt.Sprint(seen)
	for _, unsafe := range []string{"192.0.2.9", "sw1-1.cfg", "running-config", "destination_filename", "19 bytes", "s3cret"} {
		if strings.Contains(out, unsafe) {
			t.Error("leaked metadata")
		}
	}
}

func TestSession_HooksPreserveInputs(t *testing.T) {
	t.Parallel()
	for _, method := range []string{"Collect", "Run", "RunScript"} {
		t.Run(method, func(t *testing.T) {
			t.Parallel()
			const query = "display clock"
			commands := []string{query}
			cmd := terminal.Command{Text: query, Fail: []terminal.Signature{terminal.Sig("failed", "error")}}
			sc := terminal.Script{
				Name: "clock", Vars: map[string]string{"what": "clock"},
				Steps: []terminal.ScriptStep{{Send: "display {{.what}}", Expect: []terminal.Signature{terminal.Sig("clock", "UTC")}}},
			}
			script := append(append([]step{}, h3cLogin...),
				reply(query+"\n", query+"\r\n08:00 UTC\r\n<core-1>"),
				connectortest.Hangup("quit\n"))
			d := hooked(t, script, nil, func(_ context.Context, op connector.Check) error {
				if op.Op == connector.OpCommand {
					commands[0] = "display version"
					cmd.Fail[0].Pattern = "UTC"
				}
				if op.Op == connector.OpScript {
					sc.Vars["what"] = "version"
					sc.Steps[0].Expect[0].Pattern = "replaced"
					sc.Steps[0].Send = "display startup"
				}
				return nil
			})
			op, closeErr := d.Open(t.Context(), dev("h3c"), func(ctx context.Context, s *connector.Session) error {
				switch method {
				case "Collect":
					_, err := s.Collect(ctx, commands, nil)
					return err
				case "Run":
					r, err := s.Run(ctx, cmd)
					if !r.OK() {
						t.Errorf("changed rejection signature: %s", r.Reason())
					}
					return err
				default:
					_, err := s.RunScript(ctx, sc)
					return err
				}
			})
			if op != nil || closeErr != nil {
				t.Fatal(op, closeErr)
			}
		})
	}
}

// A vetoed operation sends nothing and the session stays usable; After
// still sees the veto.
func TestHookVetoesWrite(t *testing.T) {
	t.Parallel()
	var after connector.Event
	veto := func(_ context.Context, c connector.Check) error {
		if c.Op == connector.OpWrite {
			return errPolicy
		}
		return nil
	}
	obs := func(_ context.Context, e connector.Event) {
		if e.Op == connector.OpWrite && e.Kind == connector.OperationFinished {
			after = e
		}
	}
	script := append(append([]step{}, h3cLogin...),
		reply("display clock\n", "display clock\r\n08:00:00 UTC\r\n<core-1>"),
		connectortest.Hangup("quit\n"))
	d := hooked(t, script, obs, veto)
	opErr, closeErr := d.Open(t.Context(), dev("h3c"), func(ctx context.Context, s *connector.Session) error {
		err := s.Write(ctx, change.Command{Text: "undo ntp-service enable"})
		if code(err) != failure.CodeInvalid || failure.Reason(err) != "vetoed" || !errors.Is(err, errPolicy) {
			t.Errorf("write: %v", err)
		}
		_, err = s.Show(ctx, "display clock")
		return err
	})
	if opErr != nil || closeErr != nil {
		t.Fatal(opErr, closeErr)
	}
	if after.Reason != "vetoed" {
		t.Errorf("after = %+v", after)
	}
}

// Pause Apply before its first terminal call, when the terminal receive slot
// is free. Only the owner of the entire operation may issue a command.
func TestApplyOwnsSessionAcrossHooks(t *testing.T) {
	t.Parallel()
	started, resume := make(chan struct{}), make(chan struct{})
	var observed journal
	h := func(_ context.Context, c connector.Check) error {
		if c.Op == connector.OpApply && c.Phase == connector.CheckOperation {
			close(started)
			<-resume
		}
		if c.Op == connector.OpCommand {
			t.Error("busy Show reached policy")
			return errPolicy
		}
		if c.Phase == connector.CheckSend {
			observed.add(string(c.Op) + ":" + c.Text)
		}
		return nil
	}
	script := append(append([]step{}, h3cLogin...),
		reply("system-view\n", "system-view\r\n[core-1]"),
		reply("sysname core-1\n", "sysname core-1\r\n[core-1]"),
		reply("return\n", "return\r\n<core-1>"),
		reply("save force\n", "save force\r\nSaved the current configuration to mainboard device successfully.\r\n<core-1>"),
		connectortest.Hangup("quit\n"))
	opErr, closeErr := hooked(t, script, nil, h).Open(t.Context(), dev("h3c"), func(ctx context.Context, s *connector.Session) error {
		done := make(chan error, 1)
		go func() {
			_, err := s.Apply(ctx, connector.ConfigSet{Lines: change.Commands("sysname core-1"), Save: true})
			done <- err
		}()
		<-started
		_, err := s.Show(ctx, "display clock")
		close(resume)
		if code(err) != failure.CodeBusy {
			t.Errorf("overlapping Show = %v", err)
		}
		return <-done
	})
	if opErr != nil || closeErr != nil {
		t.Fatal(opErr, closeErr)
	}
	want := "apply:sysname core-1,save:save force"
	if got := strings.Join(observed.get(), ","); got != want {
		t.Fatalf("command owners %q, want %q", got, want)
	}
}
func TestApplyPolicyStages(t *testing.T) {
	t.Parallel()
	for _, phase := range []connector.Phase{connector.CheckPlan, connector.CheckSend} {
		t.Run(string(phase), func(t *testing.T) {
			t.Parallel()
			script := slices.Clone(h3cLogin)
			if phase == connector.CheckSend {
				script = append(script, reply("system-view\n", "system-view\r\n[core-1]"),
					reply("interface GigabitEthernet1/0/1\n", "interface GigabitEthernet1/0/1\r\n[core-1-GigabitEthernet1/0/1]"),
					reply("return\n", "return\r\n<core-1>"))
			}
			script = append(script, connectortest.Hangup("quit\n"))
			policy := func(_ context.Context, c connector.Check) error {
				if c.Op == connector.OpApply && c.Phase == phase && c.Text == "shutdown" {
					return errPolicy
				}
				return nil
			}
			d := hooked(t, script, nil, policy)
			op, closeErr := d.Open(t.Context(), dev("h3c"), func(ctx context.Context, s *connector.Session) error {
				r, err := s.Apply(ctx, connector.ConfigSet{Lines: change.Commands("interface GigabitEthernet1/0/1", "shutdown")})
				if !errors.Is(err, errPolicy) || !s.Healthy() || r.Unanswered() || (r.Accepted() == 1) != (phase == connector.CheckSend) {
					t.Errorf("apply=%+v err=%v", r, err)
				}
				return nil
			})
			if op != nil || closeErr != nil {
				t.Fatal(op, closeErr)
			}
		})
	}
}

func TestPolicyMasksAndIsolates(t *testing.T) {
	t.Parallel()
	script := append(slices.Clone(h3cLogin), connectortest.Hangup("quit\n"))
	var order []int
	policy := func(i int) connector.Policy {
		return func(_ context.Context, c connector.Check) error {
			if c.Op == connector.OpWrite && c.Phase != connector.CheckOperation {
				if !c.Sensitive || c.Text != secret.Mask {
					t.Error("unmasked policy input")
				}
				order = append(order, i)
				if i == 2 {
					panic("sensitive error")
				}
			}
			return nil
		}
	}
	observer := func(context.Context, connector.Event) { panic("broken observer") }
	d := hooked(t, script, observer, policy(1), policy(2), policy(3))
	op, closeErr := d.Open(t.Context(), dev("h3c"), func(ctx context.Context, s *connector.Session) error {
		return s.Write(ctx, change.Command{Text: "secret command", Sensitive: true})
	})
	if failure.Reason(op) != "policy_panic" || closeErr != nil || !slices.Equal(order, []int{1, 2}) {
		t.Fatal(order, op, closeErr)
	}
}

func TestLoginPolicy(t *testing.T) {
	t.Parallel()
	for _, phase := range []connector.Phase{connector.CheckReady, connector.CheckOperation} {
		t.Run(string(phase), func(t *testing.T) {
			t.Parallel()
			var script []step
			if phase == connector.CheckReady {
				script = append(slices.Clone(h3cLogin), connectortest.Hangup("quit\n"))
			}
			d := hooked(t, script, nil, func(_ context.Context, c connector.Check) error {
				if c.Phase == phase {
					return errPolicy
				}
				return nil
			})
			if s, err := d.Dial(t.Context(), dev("h3c")); s != nil || !errors.Is(err, errPolicy) {
				t.Fatal(err)
			}
		})
	}
}

func TestReadEntrypointsRejectChanges(t *testing.T) {
	t.Parallel()
	script := append(slices.Clone(h3cLogin), connectortest.Hangup("quit\n"))
	err := open(t, "h3c", script[:len(script)-1], func(ctx context.Context, s *connector.Session) error {
		if _, err := s.Show(ctx, "reboot"); failure.Reason(err) != "not_read_only" {
			t.Fatal(err)
		}
		if _, err := s.Collect(ctx, []string{"display clock", "system-view"}, nil); failure.Reason(err) != "not_read_only" {
			t.Fatal(err)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestRoleLossDuringBatch(t *testing.T) {
	t.Parallel()
	script := []step{send("SG-6000(M)# "), reply("terminal length 0\n", "\r\nSG-6000(M)# "),
		reply("set first\n", "\r\nSG-6000(B)# "), reply("show clock\n", "\r\nUTC\r\nSG-6000(M)# ")}
	err := open(t, "hillstone", script, func(ctx context.Context, s *connector.Session) error {
		r, err := s.RunScript(ctx, terminal.Script{Name: "change", Steps: []terminal.ScriptStep{{Send: "set first"}, {Send: "set second"}}})
		if failure.Reason(err) != "ha_backup" || len(r.Steps) < 1 || s.State().Writable {
			t.Fatal(err, r)
		}
		if _, err := s.Show(ctx, "show clock"); err != nil {
			return err
		}
		if err := s.Write(ctx, change.Command{Text: "set third"}); err == nil || s.State().Writable {
			t.Fatal("privilege restored without reconnect")
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestPreflightIncludesDependentSaveAndWrite(t *testing.T) {
	t.Parallel()
	for _, kind := range []connector.OpKind{connector.OpSave, connector.OpWrite} {
		t.Run(string(kind), func(t *testing.T) {
			t.Parallel()
			script := append(slices.Clone(h3cLogin), connectortest.Hangup("quit\n"))
			reject := func(_ context.Context, c connector.Check) error {
				if c.Op == kind && c.Phase == connector.CheckPlan {
					return errPolicy
				}
				return nil
			}
			d := hooked(t, script, func(_ context.Context, e connector.Event) {
				if e.Kind == connector.OperationStarted && (e.Op == connector.OpPreflight || e.Op == connector.OpApply) && !e.Save {
					t.Errorf("missing save intent on %s", e.Op)
				}
			}, reject)
			op, closeErr := d.Open(t.Context(), dev("h3c"), func(ctx context.Context, s *connector.Session) error {
				lines := change.Commands("interface GigabitEthernet1/0/1", "shutdown")
				if kind == connector.OpWrite {
					return s.Preflight(ctx, lines, "", true)
				}
				rep, err := s.Apply(ctx, connector.ConfigSet{Lines: lines, Save: true})
				if rep.Saved || len(rep.Lines) != 0 || !s.Healthy() {
					t.Errorf("veto applied changes: %+v", rep)
				}
				return err
			})
			if !errors.Is(op, errPolicy) || closeErr != nil {
				t.Fatal(op, closeErr)
			}
		})
	}
}

func TestRuntimeCaptureIsCheckedBeforeSend(t *testing.T) {
	t.Parallel()
	script := append(slices.Clone(h3cLogin),
		reply("display clock\n", "display clock\r\nzone=UTC\r\n<core-1>"),
		connectortest.Hangup("quit\n"))
	var plan, actual []string
	var planIDs, sendIDs []int
	guard := func(_ context.Context, c connector.Check) error {
		if c.Op != connector.OpScript {
			return nil
		}
		if c.Phase == connector.CheckPlan {
			plan = append(plan, c.Text)
			planIDs = append(planIDs, c.Step)
		}
		if c.Phase == connector.CheckSend {
			actual = append(actual, c.Text)
			sendIDs = append(sendIDs, c.Step)
			if c.Text == "set zone UTC" {
				return errPolicy
			}
		}
		return nil
	}
	var denied int
	d := hooked(t, script, func(_ context.Context, e connector.Event) {
		if e.Kind == connector.PolicyDenied {
			denied = e.Step
		}
	}, guard)
	op, closeErr := d.Open(t.Context(), dev("h3c"), func(ctx context.Context, s *connector.Session) error {
		res, err := s.RunScript(ctx, terminal.Script{Name: "capture", Steps: []terminal.ScriptStep{
			{Send: "display clock", Capture: []terminal.Signature{terminal.Sig("zone", "zone=(?P<zone>[A-Z]+)")}},
			{Send: "set zone {{.zone}}"},
			{Send: "display version"},
		}})
		if res.Failed != 1 || len(res.Steps) != 2 || !res.Steps[0].OK() || res.Steps[1].Response.Sent || !s.Healthy() {
			t.Errorf("partial script: %+v", res)
		}
		return err
	})
	if denied != 2 || !slices.Equal(planIDs, []int{1, 3}) || !slices.Equal(sendIDs, []int{1, 2}) {
		t.Errorf("step IDs: plan %v send %v", planIDs, sendIDs)
	}
	if !errors.Is(op, errPolicy) || closeErr != nil || !slices.Equal(plan, []string{"display clock", "display version"}) || !slices.Equal(actual, []string{"display clock", "set zone UTC"}) {
		t.Fatal(op, closeErr, plan, actual)
	}
}

func TestLoginRetainsEarlierHAEvidence(t *testing.T) {
	t.Parallel()
	script := []step{send("SG-6000(B)# "), reply("terminal length 0\n", "\r\nSG-6000# ")}
	err := open(t, "hillstone", script, func(ctx context.Context, s *connector.Session) error {
		return s.Write(ctx, change.Command{Text: "set first"})
	})
	if failure.Reason(err) != "ha_backup" {
		t.Fatalf("lost role evidence: %v", err)
	}
}

func TestCloseRetainsAcceptedLineAndOnlyCleansUp(t *testing.T) {
	t.Parallel()
	script := append(slices.Clone(h3cLogin),
		reply("system-view\n", "system-view\r\n[core-1]"),
		reply("description first\n", "description first\r\n[core-1]"),
		reply("return\n", "return\r\n<core-1>"),
		connectortest.Hangup("quit\n"))
	ack := make(chan struct{})
	var observed events
	observer := func(ctx context.Context, e connector.Event) {
		observed.Observe(ctx, e)
		if e.Op == connector.OpApply && e.Terminal.Kind == terminal.CommandDone && e.Terminal.Verdict == terminal.Accepted {
			close(ack)
			<-ctx.Done()
		}
	}
	d := hooked(t, script, observer)
	s, err := d.Dial(t.Context(), dev("h3c"))
	if err != nil {
		t.Fatal(err)
	}
	finished := make(chan error, 1)
	var report connector.ApplyReport
	go func() {
		var applyErr error
		report, applyErr = s.Apply(t.Context(), connector.ConfigSet{Lines: change.Commands("description first", "shutdown"), Save: true})
		finished <- applyErr
	}()
	select {
	case <-ack:
	case err := <-finished:
		_ = s.Close()
		t.Fatalf("operation ended before acknowledgement: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if err := <-finished; err == nil || report.Accepted() != 1 || report.Saved || report.Unanswered() {
		t.Fatalf("partial report %+v err %v", report, err)
	}
	var starts, ends, arrivals int
	for _, e := range observed.got {
		if e.Terminal.Kind == terminal.ModeStart {
			starts++
		}
		if e.Terminal.Kind == terminal.ModeDone {
			ends++
		}
		if e.Terminal.Kind == terminal.ModeChanged {
			arrivals++
		}
	}
	if starts != 2 || ends != starts || arrivals < 2 {
		t.Fatalf("navigation start=%d done=%d arrivals=%d", starts, ends, arrivals)
	}
}

func TestCandidatePreflightChecksActualProcedure(t *testing.T) {
	t.Parallel()
	const op = "\r\nadmin@fw(active)> "
	script := append([]step{send(op), reply("set cli pager off\n", op)}, bye(t, "palo_alto")...)
	var checked []string
	policy := func(_ context.Context, c connector.Check) error {
		if c.Op == connector.OpCommit && c.Phase == connector.CheckPlan {
			checked = append(checked, c.Text)
			if c.Text == "commit" {
				return errPolicy
			}
		}
		return nil
	}
	d := hooked(t, script, nil, policy)
	const command = "set deviceconfig system hostname fw"
	err, closeErr := d.Open(t.Context(), dev("palo_alto"), func(ctx context.Context, s *connector.Session) error {
		return s.PreflightSharedCommit(ctx, change.Commands(command))
	})
	if !errors.Is(err, errPolicy) || closeErr != nil || !slices.Equal(checked, []string{"configure", command, "commit"}) {
		t.Fatal(err, closeErr, checked)
	}
}

func TestSensitiveWriteDoesNotDiscloseLengths(t *testing.T) {
	t.Parallel()
	const command = "description private-example"
	script := append(slices.Clone(h3cLogin), reply(command+"\n", command+"\r\n<core-1>"), connectortest.Hangup("quit\n"))
	var checks []connector.Phase
	var seen []connector.Event
	policy := func(_ context.Context, c connector.Check) error {
		if c.Op == connector.OpWrite && c.Phase != connector.CheckOperation {
			if !c.Sensitive || c.Text != secret.Mask {
				t.Error("policy saw sensitive value")
			}
			checks = append(checks, c.Phase)
		}
		return nil
	}
	observer := func(_ context.Context, e connector.Event) {
		if e.Op == connector.OpWrite && e.Terminal.Kind == terminal.CommandDone {
			seen = append(seen, e)
		}
	}
	op, closeErr := hooked(t, script, observer, policy).Open(t.Context(), dev("h3c"), func(ctx context.Context, s *connector.Session) error {
		return s.Write(ctx, change.Command{Text: command, Sensitive: true})
	})
	if op != nil || closeErr != nil || !slices.Equal(checks, []connector.Phase{connector.CheckPlan, connector.CheckSend}) || len(seen) != 1 {
		t.Fatal(op, closeErr, checks, len(seen))
	}
	event := seen[0].Terminal
	if !event.Sent || !event.Sensitive || event.Written != 0 || event.Bytes != 0 || strings.Contains(fmt.Sprint(seen), command) {
		t.Error("sensitive completion must retain only the verdict")
	}
}

func TestRoleLossWhilePolicyWaits(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		const prompt = "SG-6000(M)# "
		login := []step{send(prompt), reply("terminal length 0\n", "\r\n"+prompt)}
		first := append(slices.Clone(login),
			connectortest.Later(250*time.Millisecond, "\r\nSG-6000(B)# \r\n"+prompt),
			reply("show clock\n", "\r\nUTC\r\n"+prompt), connectortest.Hangup("exit\n"))
		next := append(slices.Clone(login), reply("set first\n", "\r\n"+prompt), connectortest.Hangup("exit\n"))
		o := options(t, connectortest.NewDialer(t, first, next))
		var checked int
		o.Policies = []connector.Policy{func(_ context.Context, c connector.Check) error {
			if c.Write && c.Phase == connector.CheckSend {
				checked++
				if checked == 1 {
					time.Sleep(time.Second)
				}
			}
			return nil
		}}
		d, err := connector.NewDialer(o)
		if err != nil {
			t.Fatal(err)
		}
		op, closeErr := d.Open(t.Context(), dev("hillstone"), func(ctx context.Context, s *connector.Session) error {
			err := s.Write(ctx, change.Command{Text: "set first"})
			if err == nil || s.State().Writable || !s.Healthy() {
				t.Fatal("queued promotion restored write access", err, s.State())
			}
			if err := s.Write(ctx, change.Command{Text: "set first"}); err == nil {
				t.Fatal("did not preserve lost privilege")
			}
			if checked != 1 {
				t.Fatalf("policy called %d times", checked)
			}
			_, err = s.Show(ctx, "show clock")
			return err
		})
		if op != nil || closeErr != nil {
			t.Fatal(op, closeErr)
		}
		op, closeErr = d.Open(t.Context(), dev("hillstone"), func(ctx context.Context, s *connector.Session) error {
			return s.Write(ctx, change.Command{Text: "set first"})
		})
		if op != nil || closeErr != nil || checked != 2 {
			t.Fatal("reconnect", op, closeErr, checked)
		}
	})
}
