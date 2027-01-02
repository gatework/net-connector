package driver

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"strings"

	"github.com/gatework/net-connector/terminal"
	"github.com/gatework/netops/v2/capture"
	"github.com/gatework/netops/v2/failure"
)

// ConfigPlan describes the ordered read for one resolved driver. A zero
// plan has no commands and cannot validate a capture.
type ConfigPlan struct {
	driver Driver
	reader ConfigReader
	steps  []terminal.Command
}

// ReadConfigPlan returns the platform's read procedure without doing I/O.
func ReadConfigPlan(d Driver) (ConfigPlan, error) {
	if !walk(d, nil) {
		return ConfigPlan{}, configError(ErrUnsupported)
	}
	reader, ok := As[ConfigReader](d)
	if !ok {
		return ConfigPlan{}, configError(ErrUnsupported)
	}
	steps := cloneSteps(reader.ConfigSteps())
	// The plan publishes command names for lookup in recorded observations.
	if len(steps) == 0 || slices.ContainsFunc(steps, func(c terminal.Command) bool { return c.Sensitive }) {
		return ConfigPlan{}, configError(ErrUnsupported)
	}
	return ConfigPlan{driver: d, reader: reader, steps: steps}, nil
}

func cloneSteps(src []terminal.Command) []terminal.Command {
	dst := slices.Clone(src)
	for i := range dst {
		dst[i] = dst[i].Clone()
	}
	return dst
}

// Steps returns a private copy of the live read, including mode and timeout.
func (p ConfigPlan) Steps() []terminal.Command { return cloneSteps(p.steps) }

// BodyStep reports which zero-based responses become invalid if the read
// fails. Guard responses remain useful independent observations.
func (p ConfigPlan) BodyStep(index int) bool {
	if index < 0 || index >= len(p.steps) {
		return false
	}
	scoped, ok := p.reader.(interface{ ConfigBodyStep(index int) bool })
	return !ok || scoped.ConfigBodyStep(index)
}

// Commands returns the requested commands including any repeated steps.
func (p ConfigPlan) Commands() []string {
	out := make([]string, len(p.steps))
	for i, step := range p.steps {
		out[i] = step.Text
	}
	return out
}

// Verify checks one recorded response with the same rejection signatures
// and completeness checks used online. A multi-step plan always requires
// the complete live procedure.
func (p ConfigPlan) Verify(command, prompt string, body []string) (string, error) {
	if len(p.steps) != 1 || p.steps[0].Text != command {
		return "", configError(ErrUnsupported)
	}
	response, err := p.driver.Grammar().RecordedResponse(p.steps[0], body)
	if err != nil {
		return "", err
	}
	response.Prompt = prompt
	return p.CleanConfig([]terminal.Response{response})
}

// VerifyOutput validates a single recorded output. A failed read cannot
// provide a configuration, even if its partial body looks complete.
func (p ConfigPlan) VerifyOutput(ctx context.Context, o capture.Output) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if !o.OK() {
		if !o.Failure.Valid() {
			return "", failure.New(failure.CodeInvalid, "configuration response")
		}
		return "", failure.New(o.Failure, "configuration response")
	}
	lines, err := o.Body(ctx, nil)
	if err != nil {
		return "", err
	}
	// Body already removes a bare command. Only the original first line
	// can be an echo prefixed by the prompt seen before the command.
	if len(lines) > 0 && lines[0].Number == 1 && recordedEcho(o, lines[0].Text) {
		lines = lines[1:]
	}
	body := make([]string, len(lines))
	for i, line := range lines {
		body[i] = line.Text
	}
	return p.Verify(o.Command, o.Prompt, body)
}

func recordedEcho(o capture.Output, first string) bool {
	prefix, ok := strings.CutSuffix(strings.TrimSpace(first), strings.TrimSpace(o.Command))
	if !ok {
		return false
	}
	var before string
	if o.RecordedPrompts != nil {
		before = strings.TrimSpace(o.RecordedPrompts.Before)
	}
	prompt := cmp.Or(before, strings.TrimSpace(o.Prompt))
	return prompt != "" && strings.TrimSpace(prefix) == prompt
}

// CleanConfig accepts only the complete, ordered responses from this live
// plan. For a recorded body use Verify, which reclassifies the transcript
// and never reconstructs missing guard steps.
func (p ConfigPlan) CleanConfig(rs []terminal.Response) (string, error) {
	if len(p.steps) == 0 {
		return "", configError(ErrUnsupported)
	}
	if len(rs) != len(p.steps) {
		return "", configError(ErrIncomplete)
	}
	for i, r := range rs {
		if r.Command != p.steps[i].Text || r.Verdict == terminal.Unanswered {
			return "", configError(ErrIncomplete)
		}
		if !r.OK() {
			return "", failure.New(failure.CodeRejected, "configuration response").Because(string(r.Reason()))
		}
	}
	text, err := p.reader.CleanConfig(rs)
	if err != nil {
		// A supported read with an inconclusive body is incomplete, even
		// when the driver cannot interpret the particular format.
		if errors.Is(err, ErrUnsupported) {
			return "", failure.Wrap(failure.CodeIncomplete, "configuration response", err)
		}
		return "", configError(err)
	}
	return text, nil
}

// Keep the driver cause and the same stable diagnostics as a live config read.
func configError(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, ErrUnsupported):
		return failure.Wrap(failure.CodeUnsupported, "configuration response", err)
	case errors.Is(err, ErrIncomplete):
		return failure.Wrap(failure.CodeIncomplete, "configuration response", err).Because("config_truncated")
	default:
		return failure.Wrap(failure.CodeIncomplete, "configuration response", err)
	}
}
