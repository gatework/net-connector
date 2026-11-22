package terminal_test

import (
	"testing"
	"time"

	"github.com/gatework/expect/record"
	"github.com/gatework/net-connector/connectortest"
	"github.com/gatework/net-connector/terminal"
	"github.com/gatework/netops/failure"
)

// A command that times out leaves the device's state unknown: the session
// refuses every later call without sending a byte.
func TestTimeoutBreaksSession(t *testing.T) {
	t.Parallel()
	s, dev := session(t, steps(
		connectortest.Reply("copy running-config startup-config\n", "copy running-config startup-config\r\nBuilding configuration..."),
	)...)
	if err := s.Login(t.Context()); err != nil {
		t.Fatal(err)
	}
	_, err := s.Run(t.Context(), terminal.Command{Text: "copy running-config startup-config", Timeout: 100 * time.Millisecond})
	if code(err) != failure.CodeTimeout {
		t.Fatalf("err = %v", err)
	}
	if s.Healthy() {
		t.Fatal("healthy after a timeout")
	}
	before := dev.Received()
	if _, err := s.Run(t.Context(), terminal.Command{Text: "show clock"}); code(err) != failure.CodeClosed || failure.Reason(err) != string(terminal.ReasonDesynced) {
		t.Fatalf("after timeout: %v", err)
	}
	if err := s.Logout(t.Context()); code(err) != failure.CodeClosed {
		t.Fatalf("logout after timeout: %v", err)
	}
	if got := dev.Received(); got != before {
		t.Fatalf("sent %q after the session broke", got[len(before):])
	}
}

// An abort that does not bring the prompt back breaks the session.
func TestFailedAbortBreaksSession(t *testing.T) {
	t.Parallel()
	s, _ := session(t, steps(
		connectortest.Reply("clear counters\n", "clear counters\r\nClear counters [confirm]"),
		connectortest.Hangup("\x03"),
	)...)
	if err := s.Login(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Run(t.Context(), terminal.Command{Text: "clear counters"}); code(err) != failure.CodeInteraction {
		t.Fatalf("err = %v", err)
	}
	if s.Healthy() {
		t.Fatal("healthy after a failed abort")
	}
}

// Logout leaves configuration mode before it logs out.
func TestLogoutLeavesConfiguration(t *testing.T) {
	t.Parallel()
	g := grammar()
	g.Logout = "exit"
	stream, _ := connectortest.Start(t, steps(
		connectortest.Reply("configure terminal\n", "configure terminal\r\nsw1(config)#"),
		connectortest.Reply("end\n", "end\r\nsw1#"),
		connectortest.Hangup("exit\n"),
	)...)
	s, err := terminal.New(stream, g, creds(), terminal.Options{Timeout: 2 * time.Second, Recorder: record.Disabled()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	if err := s.Login(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := s.Enter(t.Context(), terminal.ModeConfig); err != nil {
		t.Fatal(err)
	}
	if err := s.Logout(t.Context()); err != nil {
		t.Fatal(err)
	}
}

// A capture step that finds nothing fails the procedure before the step
// that would use it is sent.
func TestProcedureCapture(t *testing.T) {
	t.Parallel()
	p := terminal.Procedure{
		Name: "export",
		Steps: []terminal.Command{
			{Text: "show boot", Capture: []terminal.Signature{terminal.Sig("boot", `(?m)^BOOT variable = (?P<file>\S+);`)}},
			{Text: "copy {file} tftp://192.0.2.9/sw1.cfg"},
		},
		Success: []terminal.Signature{terminal.Sig("file_sent", `(?P<bytes>\d+) bytes copied`)},
	}
	t.Run("captured", func(t *testing.T) {
		t.Parallel()
		s, _ := session(t, steps(
			connectortest.Reply("show boot\n", "show boot\r\nBOOT variable = flash:sw1.cfg;\r\nsw1#"),
			connectortest.Reply("copy flash:sw1.cfg tftp://192.0.2.9/sw1.cfg\n", "copy flash:sw1.cfg tftp://192.0.2.9/sw1.cfg\r\n812 bytes copied\r\nsw1#"),
		)...)
		if err := s.Login(t.Context()); err != nil {
			t.Fatal(err)
		}
		rec, err := s.Execute(t.Context(), p)
		if err != nil || rec.Values["file"] != "flash:sw1.cfg" || rec.Values["bytes"] != "812" {
			t.Fatalf("%+v %v", rec.Values, err)
		}
	})
	t.Run("missing", func(t *testing.T) {
		t.Parallel()
		s, _ := session(t, steps(
			connectortest.Reply("show boot\n", "show boot\r\nBOOT variable = ;\r\nsw1#"),
		)...)
		if err := s.Login(t.Context()); err != nil {
			t.Fatal(err)
		}
		if _, err := s.Execute(t.Context(), p); code(err) != failure.CodeUnconfirmed || failure.Reason(err) != string(terminal.ReasonNoCapture) {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("unsafe", func(t *testing.T) {
		t.Parallel()
		s, _ := session(t, steps(
			connectortest.Reply("show boot\n", "show boot\r\nBOOT variable = a;reload;\r\nsw1#"),
		)...)
		if err := s.Login(t.Context()); err != nil {
			t.Fatal(err)
		}
		if _, err := s.Execute(t.Context(), p); code(err) != failure.CodeUnconfirmed {
			t.Fatalf("err = %v", err)
		}
	})
}
