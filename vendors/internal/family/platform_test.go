package family_test

import (
	"regexp"
	"testing"

	"github.com/gatework/net-connector/driver"
	"github.com/gatework/net-connector/terminal"
	"github.com/gatework/net-connector/vendors/internal/family"
	"github.com/gatework/netops/v2/device"
)

func TestNewPlatform_OwnsReadPolicyAndIdentity(t *testing.T) {
	t.Parallel()
	base := driver.MustNewBase("test", terminal.Grammar{Prompts: []terminal.Prompt{{Mode: terminal.ModeUser, Expr: terminal.Host + ">"}}})
	verbs := []string{"show"}
	match := driver.Matcher{Any: []driver.Matcher{{Any: []driver.Matcher{{Vendor: regexp.MustCompile("^acme$")}}}}}
	queries := []string{"/info"}
	p := family.NewPlatform(base, match, family.Reads{Verbs: verbs, Exact: queries})
	queries[0] = "/clear"
	verbs[0] = "write"
	match.Any[0].Any[0].Vendor = regexp.MustCompile("^other$")
	if !p.Match(device.Identity{Vendor: "acme"}) || p.Match(device.Identity{Vendor: "other"}) {
		t.Fatal("matcher references constructor inputs")
	}
	if !p.ReadOnly("show version") || p.ReadOnly("write") || !p.ReadOnly("/info") || p.ReadOnly("/clear") {
		t.Fatal("read policy references constructor inputs")
	}
}

func TestReadCommand_OwnsInputAndOutput(t *testing.T) {
	t.Parallel()
	cmd := terminal.Command{
		Text:    "show config",
		Rules:   []terminal.Rule{{Name: "expected"}},
		Fail:    []terminal.Signature{terminal.Sig("reject", "rejected")},
		Capture: []terminal.Signature{terminal.Sig("file", "file")},
	}
	pre := []*regexp.Regexp{regexp.MustCompile("^header$")}
	read := family.ReadCommand(cmd, "^done$", pre...)
	pre[0] = regexp.MustCompile("^done$")
	for _, copied := range []terminal.Command{cmd, read.ConfigSteps()[0]} {
		copied.Rules[0].Name = "changed"
		copied.Fail[0].Pattern = "changed"
		copied.Capture[0].Pattern = "changed"
	}
	got := read.ConfigSteps()[0]
	if got.Rules[0].Name != "expected" || got.Fail[0].Pattern != "rejected" || got.Capture[0].Pattern != "file" {
		t.Fatalf("command changed: %+v", got)
	}
	if text, err := read.CleanConfig([]terminal.Response{{Body: []string{"header", "body", "done"}}}); err != nil || text != "body\ndone" {
		t.Fatalf("filtered text = %q, %v", text, err)
	}
}
