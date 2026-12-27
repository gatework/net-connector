package bootstrap

import (
	"errors"
	"strings"
	"testing"

	"github.com/gatework/net-connector/driver"
	"github.com/gatework/netops/v2/failure"
)

func TestCleanConfigUsesRegisteredResponse(t *testing.T) {
	t.Parallel()
	const command = "display current-configuration"
	body := []string{"version 7", " sysname LAB", " description Press any key to continue with console setup", " description Press any key to continue", "return"}
	if got, err := CleanConfig("h3c", command, body); err != nil || got != strings.Join(body, "\n") {
		t.Fatalf("complete configuration with pager prose: %q, %v", got, err)
	}
	for _, tc := range []struct {
		name, platform, command string
		body                    []string
		code                    failure.Code
		cause                   error
		reason                  string
	}{
		{"missing trailer", "h3c", command, body[:2], failure.CodeIncomplete, driver.ErrIncomplete, "config_truncated"},
		{"residual marker", "h3c", command, []string{"version 7", "---- More ----", "return"}, failure.CodeIncomplete, nil, ""},
		{"standalone prompt", "h3c", command, []string{"version 7", "  Press any key to continue (Q to quit)  ", "return"}, failure.CodeIncomplete, nil, ""},
		{"rejected", "cisco_nxos", "show running-config", []string{"% Invalid input detected at '^' marker."}, failure.CodeRejected, nil, ""},
		{"multiple steps", "palo_alto", "show", []string{"set deviceconfig system hostname LAB"}, failure.CodeUnsupported, driver.ErrUnsupported, ""},
		{"filtered command", "h3c", command + " | include hostname", body, failure.CodeUnsupported, driver.ErrUnsupported, ""},
		{"unknown platform", "unknown", command, body, failure.CodeUnsupported, driver.ErrUnsupported, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := CleanConfig(tc.platform, tc.command, tc.body)
			if got != "" || failure.Primary(err) != tc.code || tc.cause != nil && !errors.Is(err, tc.cause) || tc.reason != "" && failure.Reason(err) != tc.reason {
				t.Fatalf("read returned %q, %v", got, err)
			}
		})
	}
}
