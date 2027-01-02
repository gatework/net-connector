package script_test

import (
	"errors"
	"testing"
	"time"

	"github.com/gatework/net-connector/script"
	"github.com/gatework/net-connector/terminal"
)

func TestLoad(t *testing.T) {
	t.Parallel()
	sc, err := script.Load("testdata/rotate-ntp.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if sc.Name != "rotate-ntp" || len(sc.Steps) != 4 || sc.Steps[1].Mode != terminal.ModeConfig || sc.Steps[3].Timeout != 5*time.Minute || len(sc.Steps[0].Capture) != 1 {
		t.Fatalf("script = %+v", sc)
	}
	if sc.Steps[1].ExpectMode != terminal.ModeConfig || sc.Steps[2].RequireMode != terminal.ModeConfig ||
		sc.Steps[2].ExpectMode != terminal.ModeConfig || sc.Steps[2].Mode != terminal.ModeAny {
		t.Fatal("configuration mode constraints lost during decoding")
	}
}

func TestInvalid(t *testing.T) {
	t.Parallel()
	for name, doc := range map[string]string{
		"unknown field":          "name: x\nsteps: [{send: a, sned: b}]",
		"no steps":               "name: x\nsteps: []",
		"undefined variable":     "name: x\nsteps: [{send: 'ping {{.host}}'}]",
		"capture after use":      "name: x\nsteps: [{send: 'ping {{.host}}'}, {send: a, capture: ['(?P<host>\\S+)']}]",
		"bad regexp":             "name: x\nsteps: [{send: a, expect: ['(']}]",
		"bad mode":               "name: x\nsteps: [{send: a, mode: Root!}]",
		"bad required mode":      "name: x\nsteps: [{send: a, require_mode: Root!}]",
		"bad expected mode":      "name: x\nsteps: [{send: a, expect_mode: Root!}]",
		"conflicting modes":      "name: x\nsteps: [{send: a, mode: user, require_mode: config}]",
		"expect mode at until":   "name: x\nsteps: [{send: a, until: [Ready], expect_mode: user}, {send: b}]",
		"require mode at answer": "name: x\nsteps: [{send: a, until: [Ready]}, {send: b, require_mode: user}]",
		"bad duration":           "name: x\nsteps: [{send: a, timeout: soon}]",
		"disruptive not allowed": "name: x\nsteps: [{send: reboot, answers: [{name: c, match: '\\[Y/N\\]', reply: Y, risk: disruptive}]}]",
		"reply and secret":       "name: x\nsteps: [{send: a, answers: [{name: c, match: 'x', reply: Y, secret: password}]}]",
		"control characters":     "name: x\nsteps: [{send: \"a\\u0003\"}]",
		"until on last step":     "name: x\nsteps: [{send: a, until: ['\\?']}]",
		"bad fail regexp":        "name: x\nsteps: [{send: a, fail: ['(']}]",
		"another document":       "name: x\nsteps: [{send: a}]\n---\nname: y\nsteps: [{send: b}]",
		"broken trailing YAML":   "name: x\nsteps: [{send: a}]\n---\n[",
		"unbounded reply":        "name: x\nsteps: [{send: a, answers: [{name: c, match: 'x', reply: Y, limit: -1}]}]",
		"multiline reply":        "name: x\nsteps: [{send: a, answers: [{name: c, match: 'x', reply: \"Y\\nmore\"}]}]",
		"repeated credential":    "name: x\nsteps: [{send: a, answers: [{name: c, match: 'x', secret: password, limit: 2}]}]",
	} {
		if _, err := script.Parse([]byte(doc)); !errors.Is(err, script.ErrInvalid) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if _, err := script.Parse([]byte("name: x\nsteps: [{send: reboot, allow: disruptive, answers: [{name: c, match: '\\[Y/N\\]', reply: Y, risk: disruptive}]}]")); err != nil {
		t.Errorf("allowed disruptive answer: %v", err)
	}
}

func TestFileScriptOwnsVars(t *testing.T) {
	t.Parallel()
	f := script.File{Name: "probe", Vars: map[string]string{"what": "clock"}, Steps: []script.Step{{Send: "show {{.what}}"}}}
	sc, err := f.Script()
	if err != nil {
		t.Fatal(err)
	}
	f.Vars["what"] = "other"
	if sc.Vars["what"] != "clock" {
		t.Fatal("parsed script still references the input variables")
	}
}

func FuzzParse(f *testing.F) {
	f.Add([]byte("name: x\nsteps: [{send: a}]"))
	f.Add([]byte("name: x\nsteps: [{send: a, until: ['\\?'], fail: ['^%']}, {send: b}]"))
	f.Add([]byte("name: x\nsteps: [{send: a, require_mode: user, until: [Ready]}, {send: b, expect_mode: config}]"))
	f.Add([]byte("name: x\nvars: {a: b}\nsteps: [{send: '{{.a}}', capture: ['(?P<c>x)']}, {send: '{{.c}}'}]"))
	f.Fuzz(func(t *testing.T, data []byte) {
		sc, err := script.Parse(data)
		if err == nil {
			if verr := sc.Validate(); verr != nil {
				t.Fatalf("parsed script fails validation: %v", verr)
			}
		}
	})
}

func TestStepMaxOutput(t *testing.T) {
	t.Parallel()
	sc, err := script.Parse([]byte("name: read\nsteps: [{send: show, max_output: 4096}, {send: clock}]"))
	if err != nil || len(sc.Steps) != 2 || sc.Steps[0].MaxOutput != 4096 || sc.Steps[1].MaxOutput != 0 {
		t.Fatalf("step limits: %+v, %v", sc.Steps, err)
	}
	if _, err := script.Parse([]byte("name: read\nsteps: [{send: show, max_output: -1}]")); !errors.Is(err, script.ErrInvalid) {
		t.Fatalf("negative step limit: %v", err)
	}
}

func TestStepMaxOutputInteger(t *testing.T) {
	t.Parallel()
	for _, v := range []string{"0.5", "-0.5", "1.5", "9223372036854775808", "false"} {
		if _, err := script.Parse([]byte("name: read\nsteps: [{send: show, max_output: " + v + "}]")); !errors.Is(err, script.ErrInvalid) {
			t.Errorf("accepted invalid byte limit %s", v)
		}
	}
}

func TestAnswerLimitInteger(t *testing.T) {
	t.Parallel()
	const prefix = "name: read\nsteps: [{send: show, answers: [{name: c, match: 'x', reply: Y, "
	for _, field := range []string{"limit: 0.5", "limit: -0.5", "limit: 1.5", "limit: 9223372036854775808", "limit: false", "limti: 1", "limit: 1, limit: 2", "<<: {limit: 1.5}"} {
		if _, err := script.Parse([]byte(prefix + field + "}]}]")); !errors.Is(err, script.ErrInvalid) {
			t.Errorf("accepted invalid answer field %s", field)
		}
	}
	for _, field := range []string{"limit: 2", "<<: {limit: 2}", "<<: {limit: 1}, limit: 2"} {
		sc, err := script.Parse([]byte(prefix + field + "}]}]"))
		if err != nil {
			t.Fatalf("%s: %v", field, err)
		}
		if got := sc.Steps[0].Rules[0].Limit; got != 2 {
			t.Errorf("%s: got %d", field, got)
		}
	}
}
