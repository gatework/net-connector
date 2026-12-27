package connector_test

import (
	"context"
	"strconv"
	"strings"
	"testing"

	"github.com/gatework/net-connector/connector"
	"github.com/gatework/net-connector/terminal"
	"github.com/gatework/net-connector/vendors/paloalto"
	"github.com/gatework/netops/v2/failure"
)

func TestPANOSConfigModeBoundaries(t *testing.T) {
	t.Parallel()
	const op, config = terminal.ModePrivileged, terminal.ModeConfig
	path := []terminal.Mode{op, op, op, config, config, op, op}
	steps := paloalto.New().ConfigSteps()
	if len(steps) != len(path)-1 {
		t.Fatalf("read has %d steps", len(steps))
	}
	for i, cmd := range steps {
		t.Run(strconv.Itoa(i+1), func(t *testing.T) {
			t.Parallel()
			if cmd.RequireMode != path[i] || cmd.ExpectMode != path[i+1] {
				t.Errorf("mode contract %q -> %q", cmd.RequireMode, cmd.ExpectMode)
			}

			// Change only the prompt. A syntactically valid body and two
			// empty diffs cannot prove a read from the wrong CLI view.
			script := panConfig("", "")[:2+i+1]
			last := &script[len(script)-1]
			if path[i+1] == op {
				last.Send = strings.Replace(last.Send, "admin@fw>", "admin@fw#", 1)
				script = append(script, reply("exit\n", "\r\nadmin@fw> "))
			} else {
				last.Send = strings.Replace(last.Send, "admin@fw#", "admin@fw>", 1)
			}
			err := open(t, "palo_alto", script, func(ctx context.Context, s *connector.Session) error {
				text, raw, err := s.ConfigCapture(ctx)
				if text != "" || len(raw.Outputs) != i+1 || raw.Outputs[i].Failure != failure.CodeProtocol {
					t.Errorf("body length=%d, responses=%d, err=%v", len(text), len(raw.Outputs), err)
				}
				if !s.Healthy() || !strings.HasSuffix(strings.TrimSpace(s.Prompt()), ">") {
					t.Error("did not restore operational mode")
				}
				return err
			})
			if code(err) != failure.CodeProtocol || failure.Reason(err) != "unexpected_mode" {
				t.Fatalf("mode drift: %v", err)
			}
		})
	}
}

func TestPANOSConfigRequiresOperationalPrompt(t *testing.T) {
	t.Parallel()
	script := []step{
		send("admin@fw# "),
		reply("set cli pager off\n", "\r\nadmin@fw# "),
		reply("exit\n", "\r\nadmin@fw> "),
	}
	err := open(t, "palo_alto", script, func(ctx context.Context, s *connector.Session) error {
		text, err := s.Config(ctx)
		if text != "" || !s.Healthy() || !strings.HasSuffix(strings.TrimSpace(s.Prompt()), ">") {
			t.Error("expected a failed read and safe return to operational mode")
		}
		return err
	})
	if code(err) != failure.CodeProtocol || failure.Reason(err) != "unexpected_mode" {
		t.Fatalf("initial mode: %v", err)
	}
}
