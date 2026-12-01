package bootstrap

import (
	"errors"

	"github.com/gatework/net-connector/driver"
	"github.com/gatework/net-connector/terminal"
	"github.com/gatework/net-connector/vendors"
	"github.com/gatework/netops/failure"
)

// CleanConfig verifies a fixed, single-command configuration body using the
// built-in platform's live response grammar and completeness checks. Platforms
// requiring a multi-step read cannot be verified from a single response.
func CleanConfig(platform, command string, body []string) (string, error) {
	d, err := vendors.Builtin().Lookup(platform)
	if err != nil {
		return "", recordedConfigError(err)
	}
	reader, ok := driver.As[driver.ConfigReader](d)
	if !ok {
		return "", recordedConfigError(driver.ErrUnsupported)
	}
	steps := reader.ConfigSteps()
	if len(steps) != 1 || steps[0].Text != command {
		return "", recordedConfigError(driver.ErrUnsupported)
	}
	response, err := d.Grammar().RecordedResponse(steps[0], body)
	if err != nil {
		return "", err
	}
	if !response.OK() {
		return "", failure.New(failure.CodeRejected, "configuration response").Because(string(response.Reason()))
	}
	text, err := reader.CleanConfig([]terminal.Response{response})
	return text, recordedConfigError(err)
}

// Keep the driver cause and the same stable diagnostics as a live config read.
func recordedConfigError(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, driver.ErrUnsupported):
		return failure.Wrap(failure.CodeUnsupported, "configuration response", err)
	case errors.Is(err, driver.ErrIncomplete):
		return failure.Wrap(failure.CodeIncomplete, "configuration response", err).Because("config_truncated")
	default:
		return failure.Wrap(failure.CodeIncomplete, "configuration response", err)
	}
}
