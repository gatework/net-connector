package connector_test

import (
	"context"
	"testing"

	"github.com/gatework/net-connector/connector"
	"github.com/gatework/net-connector/terminal"
	"github.com/gatework/netops/v2/failure"
)

// Detect logs in once, without preparation, and tries each distinct probe
// in registry order: a rejected probe moves on.
func TestDetect(t *testing.T) {
	t.Parallel()
	script := []step{
		send("\r\nUser Access Verification\r\n\r\nUsername: "),
		reply("admin\n", "Password: "),
		reply("s3cret\n", "\r\nsw1#"),
		reply("display version\n", "display version\r\n        ^\r\n% Invalid input detected at '^' marker.\r\n\r\nsw1#"),
		reply("show version\n", "show version\r\nCisco IOS XE Software, Version 17.09.04a\r\nCisco IOS Software [Cupertino], Catalyst L3 Switch Software (CAT9K_IOSXE)\r\n --More-- "),
		reply(" ", "\r\nsw1 uptime is 3 weeks\r\nsw1#"),
	}
	o := options(t, connectortestDialer(t, script))
	var pages, passwords int
	o.Observe = func(_ context.Context, e connector.Event) {
		if e.Terminal.Kind == terminal.Page {
			pages++
		}
		if e.Terminal.Kind == terminal.PasswordPrompt && e.Terminal.Sensitive {
			passwords++
		}
	}
	d, err := connector.NewDialer(o)
	if err != nil {
		t.Fatal(err)
	}
	dv := dev("")
	got, err := d.Detect(t.Context(), dv)
	if pages != 1 || passwords != 1 {
		t.Errorf("pages=%d password prompts=%d", pages, passwords)
	}
	if err != nil || got != "cisco_ios" {
		t.Fatalf("detect = %q, %v", got, err)
	}
}

func TestDetectUnknown(t *testing.T) {
	t.Parallel()
	bad := "\r\n% Unknown command\r\nbox#"
	script := []step{
		send("\r\nbox#"),
		reply("display version\n", "display version"+bad),
		reply("show version\n", "show version\r\nAcme OS 1.0\r\nbox#"),
		reply("show system info\n", "show system info"+bad),
		reply("get system status\n", "get system status"+bad),
	}
	d, _ := connector.NewDialer(options(t, connectortestDialer(t, script)))
	if _, err := d.Detect(t.Context(), dev("")); code(err) != failure.CodeUnsupported || failure.Reason(err) != "unknown_platform" {
		t.Fatalf("err = %v", err)
	}
}
