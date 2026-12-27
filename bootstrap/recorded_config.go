package bootstrap

import (
	"github.com/gatework/net-connector/driver"
	"github.com/gatework/net-connector/vendors"
	"github.com/gatework/netops/v2/failure"
)

// CleanConfig verifies a fixed, single-command configuration body using the
// built-in platform's live response grammar and completeness checks. Platforms
// requiring a multi-step read cannot be verified from a single response.
func CleanConfig(platform, command string, body []string) (string, error) {
	d, err := vendors.Builtin().Lookup(platform)
	if err != nil {
		return "", failure.Wrap(failure.CodeUnsupported, "configuration response", err)
	}
	plan, err := driver.ReadConfigPlan(d)
	if err != nil {
		return "", err
	}
	return plan.Verify(command, "", body)
}
