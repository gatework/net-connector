package driver_test

import (
	"testing"

	"github.com/gatework/net-connector/driver"
)

func TestVerbsReadOnly(t *testing.T) {
	t.Parallel()
	v := driver.Verbs{"show", "display"}
	for _, tc := range []struct {
		name, command string
		want          bool
	}{
		{"spaces", "  SHOW\tclock ", true},
		{"joined", "show run|include hostname|count", true},
		{"abbreviation", "display cur | I\tname | no-more", true},
		{"trailing pipe", "show run | ", false},
		{"empty filter", "show run || include x", false},
		{"blank filter", "show run |  | include x", false},
		{"unknown filter", "show run | count-extra", false},
		{"partial abbreviation", "show run | i/other", false},
		{"trailing newline", "show clock\r\n", false},
		{"control", "show\x0bclock", false},
		{"invalid UTF-8", "show \xff", false},
		{"redirection", "display current | include x > path", false},
		{"empty head", " | count", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := v.ReadOnly(tc.command); got != tc.want {
				t.Fatalf("ReadOnly(%q) = %t, want %t", tc.command, got, tc.want)
			}
		})
	}
}
