package connector_test

import (
	"context"
	"slices"
	"testing"

	"github.com/gatework/net-connector/connector"
	"github.com/gatework/net-connector/driver"
	"github.com/gatework/net-connector/vendors"
	"github.com/gatework/netops/v2/capture"
)

func TestConfigCaptureReplaysPromptEcho(t *testing.T) {
	t.Parallel()
	const command = "display current-configuration"
	const echo = "<core-1> " + command
	const config = "sysname core-1\nreturn"
	script := append(slices.Clone(h3cLogin), reply(command+"\n", echo+"\r\nsysname core-1\r\nreturn\r\n<core-1>"))
	err := open(t, "h3c", script, func(ctx context.Context, s *connector.Session) error {
		plan, err := driver.ReadConfigPlan(s.Driver())
		if err != nil {
			return err
		}
		live, raw, err := s.ConfigCapture(ctx)
		if err != nil {
			return err
		}
		if live != config || len(raw.Outputs) != 1 {
			t.Fatalf("live = %q, outputs = %d", live, len(raw.Outputs))
		}
		replayed, err := plan.VerifyOutput(ctx, raw.Outputs[0])
		if err != nil || replayed != live {
			t.Errorf("replayed = %q, %v, want %q", replayed, err, live)
		}
		if got := raw.Outputs[0].Raw; got != echo+"\n"+config+"\n<core-1>" {
			t.Errorf("recorded transcript = %q", got)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestVerifyOutputRemovesOnlyRecordedEcho(t *testing.T) {
	t.Parallel()
	d, err := vendors.Builtin().Lookup("h3c")
	if err != nil {
		t.Fatal(err)
	}
	plan, err := driver.ReadConfigPlan(d)
	if err != nil {
		t.Fatal(err)
	}
	const command = "display current-configuration"
	const echo = "<core-1>" + command
	const diagnostic = "description " + command
	before := &capture.Prompts{Before: "<core-2> ", After: "<core-1>"}
	for _, tc := range []struct {
		name, first string
		prompts     *capture.Prompts
		want        string
	}{
		{"recorded before", "<core-2>  " + command, before, ""},
		{"no recorded prompts", echo, nil, ""},
		{"no earlier prompt", echo, &capture.Prompts{After: "<core-1>"}, ""},
		{"different earlier prompt", echo, before, echo + "\n"},
		{"diagnostic suffix", diagnostic, nil, diagnostic + "\n"},
		{"second line after bare echo", command + "\r\n" + echo, nil, echo + "\n"},
		{"second line after blank", "\r\n" + echo, nil, echo + "\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			out := capture.Output{
				Command: command, Prompt: "<core-1>", RecordedPrompts: tc.prompts,
				Raw: tc.first + "\r\nsysname core-1\r\nreturn\r\n<core-1>",
			}
			want := tc.want + "sysname core-1\nreturn"
			if got, err := plan.VerifyOutput(t.Context(), out); err != nil || got != want {
				t.Fatalf("configuration = %q, %v, want %q", got, err, want)
			}
		})
	}
}
