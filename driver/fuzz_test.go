package driver_test

import (
	"strings"
	"testing"

	"github.com/gatework/net-connector/driver"
	"github.com/gatework/net-connector/terminal"
)

// FuzzReadOnly checks that no redirection is ever classified as read-only
// and that classification never panics.
func FuzzReadOnly(f *testing.F) {
	for _, s := range []string{"show run", "show run | include x", "show run > flash:x", "display cur | redirect a", "reload", "show run | ", "show run || count", "show run\r"} {
		f.Add(s)
	}
	v := driver.Verbs{"show", "display"}
	f.Fuzz(func(t *testing.T, cmd string) {
		if !v.ReadOnly(cmd) {
			return
		}
		if err := (terminal.Command{Text: cmd}).Validate(); err != nil || strings.ContainsAny(cmd, ";&>") || strings.Contains(strings.ToLower(cmd), "redirect") {
			t.Fatalf("invalid command %q classified read-only", cmd)
		}
		for part := range strings.SplitSeq(cmd, "|") {
			if strings.TrimSpace(part) == "" {
				t.Fatalf("empty pipeline stage in read-only command %q", cmd)
			}
		}
	})
}
