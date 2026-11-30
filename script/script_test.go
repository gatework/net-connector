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
		"bad duration":           "name: x\nsteps: [{send: a, timeout: soon}]",
		"disruptive not allowed": "name: x\nsteps: [{send: reboot, answers: [{name: c, match: '\\[Y/N\\]', reply: Y, risk: disruptive}]}]",
		"reply and secret":       "name: x\nsteps: [{send: a, answers: [{name: c, match: 'x', reply: Y, secret: password}]}]",
		"control characters":     "name: x\nsteps: [{send: \"a\\u0003\"}]",
		"until on last step":     "name: x\nsteps: [{send: a, until: ['\\?']}]",
		"bad fail regexp":        "name: x\nsteps: [{send: a, fail: ['(']}]",
	} {
		if _, err := script.Parse([]byte(doc)); !errors.Is(err, script.ErrInvalid) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if _, err := script.Parse([]byte("name: x\nsteps: [{send: reboot, allow: disruptive, answers: [{name: c, match: '\\[Y/N\\]', reply: Y, risk: disruptive}]}]")); err != nil {
		t.Errorf("allowed disruptive answer: %v", err)
	}
}

func FuzzParse(f *testing.F) {
	f.Add([]byte("name: x\nsteps: [{send: a}]"))
	f.Add([]byte("name: x\nsteps: [{send: a, until: ['\\?'], fail: ['^%']}, {send: b}]"))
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
