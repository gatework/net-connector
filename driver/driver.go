package driver

import (
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/gatework/net-connector/internal/extension"
	"github.com/gatework/net-connector/terminal"
	"github.com/gatework/netops/v2/device"
	"github.com/gatework/netops/v2/secret"
)

// ErrUnsupported reports a capability the platform does not declare.
var ErrUnsupported = errors.New("driver: unsupported")

// ErrIncomplete reports output that does not prove it is whole, such as a
// configuration without its closing line.
var ErrIncomplete = errors.New("driver: incomplete")

// Driver is one platform. Registered drivers and all capabilities reachable
// through Unwrap must be immutable and safe for concurrent calls. They return
// caller-owned data, keeping per-session state out of the registry.
type Driver interface {
	// Platform is the canonical key, such as "h3c" or "cisco_nxos".
	Platform() string
	// Grammar returns the platform dialect; callers may modify the copy.
	Grammar() terminal.Grammar
}

// Classifier recognizes the platform from a normalized inventory identity.
type Classifier interface {
	Match(id device.Identity) bool
}

// ConfigReader reads the running configuration.
// A multi-step reader can implement ConfigBodyStep(index int) bool to identify
// the responses whose evidence depends on the whole guarded read.
type ConfigReader interface {
	// ConfigSteps returns the commands that read the configuration, in
	// order. Most platforms need one; PAN-OS needs a guarded sequence.
	ConfigSteps() []terminal.Command
	// CleanConfig checks the responses of every step and returns the
	// configuration text, without banners and trailers. It fails when the
	// responses do not prove a complete running configuration.
	CleanConfig(responses []terminal.Response) (string, error)
}

// Saver persists the running configuration.
type Saver interface {
	SaveProcedure() terminal.Procedure
}

// CommitOptions configure a candidate commit.
type CommitOptions struct {
	// Confirm requests a rollback window in minutes. Only a Confirmer
	// with unique revision evidence may support it. The caller verifies
	// the change before explicitly confirming that revision.
	Confirm int
	Comment string
}

// Committer commits a candidate configuration in one procedure: it enters
// the candidate, sends the body, checks and commits.
type Committer interface {
	CommitProcedure(body []string, o CommitOptions) (terminal.Procedure, error)
}

// Confirmer confirms a commit made with CommitOptions.Confirm, from
// outside configuration mode. The commit receipt must capture commit_id and
// minutes. The device must condition confirmation on this exact revision,
// including when reconnecting. A timer or a history position is insufficient.
type Confirmer interface {
	ConfirmProcedure(commitID string) (terminal.Procedure, error)
}

// Candidate edits a private candidate configuration step by step, in the
// manner of NAPALM's load/commit/discard: open, load lines, then either
// commit or discard. Only platforms whose candidate is private to the
// session and discarded when it ends declare it.
type Candidate interface {
	// OpenCandidate enters a candidate no other session can change.
	OpenCandidate() terminal.Procedure
	// LoadCandidate returns the commands that merge lines into it.
	LoadCandidate(lines []string) []terminal.Command
	// CommitCandidate checks and commits the candidate and leaves it.
	CommitCandidate(o CommitOptions) (terminal.Procedure, error)
	// DiscardCandidate drops the candidate and leaves it.
	DiscardCandidate() terminal.Procedure
}

// Checkpointer takes and restores named configuration checkpoints.
type Checkpointer interface {
	CheckpointProcedure(name string) (terminal.Procedure, error)
	RollbackProcedure(name string) (terminal.Procedure, error)
}

// Protocol is a file transfer protocol a device uses to upload.
type Protocol string

// Protocols. The zero value means TFTP.
const (
	ProtocolTFTP Protocol = "tftp"
)

// Export is where an Exporter uploads the configuration.
type Export struct {
	// Username and Password authenticate the device to a remote export destination.
	Username string
	Password secret.Secret
	// SourceInterface selects the management or data interface when supported.
	SourceInterface string
	Protocol        Protocol // empty means ProtocolTFTP
	Server          string   // server address
	File            string   // remote file name
	VRF             string   // management VRF, when the platform needs one
	// Source is the device file to upload, on platforms that upload a
	// file rather than the running configuration; empty means the file
	// the device will boot from (Comware, VRP read it from
	// "display startup").
	Source string
	// Timeout bounds the transfer command, including its interactive
	// replies. Preparatory queries keep their own deadlines. Zero uses
	// the platform default. Negative durations are invalid.
	Timeout time.Duration
}

// TFTP reports whether e asks for TFTP.
func (e Export) TFTP() bool { return e.Protocol == "" || e.Protocol == ProtocolTFTP }

// Exporter uploads the configuration from the device itself.
type Exporter interface {
	ExportProcedure(e Export) (terminal.Procedure, error)
}

// LoginState describes the HA role and its permission to make changes.
// Role names are stable identifiers and never include arbitrary device text.
type LoginState struct {
	// Role is the high-availability role, such as "active" or "standby".
	Role string
	// Writable is false when the device must not be changed through this
	// session, for example an HA standby.
	Writable bool
}

// LoginInspector reads device state after login.
type LoginInspector interface {
	AfterLogin(banner, prompt string) (LoginState, error)
}

// PromptTruncation declares a documented prompt width in bytes and a
// separate login banner signature that captures the full name as "host".
// A driver must not declare a width inferred only from a short prompt.
//
//nolint:iface // optional contract between vendor drivers and connector sessions
type PromptTruncation interface {
	PromptTruncation() (width int, banner *regexp.Regexp)
}

// PromptInspector extracts fresh HA evidence from a matched device prompt.
// A missing role returns observed=false and leaves the session unchanged.
// An explicit unrecognized role is observed, with Role "unknown" and
// Writable false. InspectPrompt is stateless and performs no I/O.
//
//nolint:iface // optional contract between vendor drivers and connector sessions
type PromptInspector interface {
	InspectPrompt(prompt string) (state LoginState, observed bool)
}

// ReadOnly decides before connecting whether a command only reads.
type ReadOnly interface {
	ReadOnly(command string) bool
}

// Detector recognizes the platform from a live session when the
// inventory does not name it.
type Detector interface {
	// DetectProbe is the read command whose output identifies the
	// platform, such as "display version".
	DetectProbe() string
	// Detect reports whether the probe's output is this platform's.
	Detect(output string) bool
}

// Fingerprint is a Detector: a probe command and the output that
// identifies the platform. Its expression is shared read-only.
type Fingerprint struct {
	Probe  string
	Output *regexp.Regexp
}

// DetectProbe implements Detector.
func (f Fingerprint) DetectProbe() string { return f.Probe }

// Detect implements Detector.
func (f Fingerprint) Detect(output string) bool {
	return f.Output != nil && f.Output.MatchString(output)
}

// Base implements Driver with a validated, privately owned grammar.
type Base struct {
	key     string
	grammar terminal.Grammar
}

// BuildBase validates a private copy of g and binds it to key.
func BuildBase(key string, g terminal.Grammar) (Base, error) {
	g = g.Clone()
	if err := g.Validate(); err != nil {
		return Base{}, fmt.Errorf("driver: %s grammar: %w", key, err)
	}
	return Base{key: key, grammar: g}, nil
}

// MustNewBase is like BuildBase but panics if g is invalid. It is intended
// for static grammars defined by vendor packages.
func MustNewBase(key string, g terminal.Grammar) Base {
	b, err := BuildBase(key, g)
	if err != nil {
		panic(err.Error())
	}
	return b
}

// NewBase binds g to key and panics if g is invalid.
//
// Deprecated: Use BuildBase for runtime grammars or MustNewBase for static grammars.
func NewBase(key string, g terminal.Grammar) Base { return MustNewBase(key, g) }

// Platform returns the key.
func (b Base) Platform() string { return b.key }

// Grammar returns a copy of the grammar.
func (b Base) Grammar() terminal.Grammar { return b.grammar.Clone() }

// Override returns a driver whose grammar is d's modified by edit, for
// site-specific prompts or banners. Capabilities of d stay reachable
// through Unwrap.
//
//nolint:iface // a decorator returns the interface it decorates
func Override(d Driver, edit func(*terminal.Grammar)) (Driver, error) {
	o := overridden{driver: d}
	if !walk(o, nil) || edit == nil {
		return nil, errors.New("driver: invalid override")
	}
	g := d.Grammar().Clone()
	edit(&g)
	var err error
	o.base, err = BuildBase(d.Platform(), g)
	if err != nil {
		return nil, fmt.Errorf("driver: override: %w", err)
	}
	return o, nil
}

type overridden struct {
	driver Driver
	base   Base
}

func (o overridden) Platform() string          { return o.base.Platform() }
func (o overridden) Grammar() terminal.Grammar { return o.base.Grammar() }
func (o overridden) Unwrap() Driver            { return o.driver }

// As finds the first capability C on d or its wrapped drivers. A nil driver
// or a chain that does not terminate within 64 drivers ends the search.
func As[C any](d Driver) (capability C, ok bool) {
	walk(d, func(current Driver) bool {
		capability, ok = current.(C)
		return !ok
	})
	return capability, ok
}

// walk checks the chain until visit asks to stop. A nil visit validates the
// entire chain before constructors call promoted methods. A bound also covers
// non-comparable wrappers and wrappers returning new instances on each call.
func walk(d Driver, visit func(Driver) bool) bool {
	const maxDepth = 64
	for range maxDepth {
		if extension.Nil(d) {
			return false
		}
		if visit != nil && !visit(d) {
			return true
		}
		u, ok := d.(interface{ Unwrap() Driver })
		if !ok {
			return true
		}
		d = u.Unwrap()
	}
	return false
}

// Verbs is a ReadOnly that accepts commands starting with one of its
// verbs, with only display filters after a pipe.
type Verbs []string

var (
	pipeFilter = regexp.MustCompile(`(?i)^[ \t]*(?:include|exclude|begin|section|count|no-more|i|e|b|s)(?:[ \t]|$)`)
	// Anything that may write a file is not a read: shell redirection,
	// Comware/VRP "redirect" and pipes that tee, append or save.
	redirect = regexp.MustCompile(`(?i)>|redirect|\b(?:tee|append)\b|\|\s*save\b`)
)

// ReadOnly reports whether command is a read command.
func (v Verbs) ReadOnly(command string) bool {
	// Check the original line before trimming away any control characters.
	if err := (terminal.Command{Text: command}).Validate(); err != nil {
		return false
	}
	head, filters, piped := strings.Cut(command, "|")
	verb := strings.TrimSpace(head)
	if i := strings.IndexAny(verb, " \t"); i >= 0 {
		verb = verb[:i]
	}
	if verb == "" || !slices.ContainsFunc(v, func(s string) bool { return strings.EqualFold(s, verb) }) {
		return false
	}
	if strings.ContainsAny(command, ";&") || redirect.MatchString(command) {
		return false
	}
	if !piped {
		return true
	}
	for f := range strings.SplitSeq(filters, "|") {
		if !pipeFilter.MatchString(f) {
			return false
		}
	}
	return true
}

// Matcher is a Classifier built from regular expressions over the
// normalized identity; empty expressions match anything.
type Matcher struct {
	Vendor, OS, Model *regexp.Regexp
	// Any lists alternative matchers; the identity matches when Vendor/OS/
	// Model all match, or when any alternative does.
	Any []Matcher
}

// Match implements Classifier.
func (m Matcher) Match(id device.Identity) bool {
	ok := func(re *regexp.Regexp, s string) bool { return re == nil || re.MatchString(s) }
	if (m.Vendor != nil || m.OS != nil || m.Model != nil) && ok(m.Vendor, id.Vendor) && ok(m.OS, id.OS) && ok(m.Model, id.Model) {
		return true
	}
	return slices.ContainsFunc(m.Any, func(a Matcher) bool { return a.Match(id) })
}

// Capability names a declared capability.
type Capability string

// Capabilities, in report order.
const (
	CapConfig        Capability = "config"
	CapSave          Capability = "save"
	CapExport        Capability = "export"
	CapCheckpoint    Capability = "checkpoint"
	CapCommit        Capability = "commit"
	CapSharedCommit  Capability = "shared_commit"
	CapLogin         Capability = "login"
	CapReadOnly      Capability = "readonly"
	CapDetect        Capability = "detect"
	CapCandidate     Capability = "candidate"
	CapConfirm       Capability = "confirm_commit"
	CapConfirmCommit            = CapConfirm
)

// Capabilities lists what d declares, in report order: the capability
// matrix a tool shows operators.
func Capabilities(d Driver) []Capability {
	var out []Capability
	add := func(ok bool, c Capability) {
		if ok {
			out = append(out, c)
		}
	}
	_, config := As[ConfigReader](d)
	_, save := As[Saver](d)
	_, export := As[Exporter](d)
	_, checkpoint := As[Checkpointer](d)
	_, commit := As[Committer](d)
	_, login := As[LoginInspector](d)
	_, readOnly := As[ReadOnly](d)
	_, detect := As[Detector](d)
	_, candidate := As[Candidate](d)
	_, confirm := As[Confirmer](d)
	add(config, CapConfig)
	add(save, CapSave)
	add(export, CapExport)
	add(checkpoint, CapCheckpoint)
	rules, edits := As[CandidatePolicy](d)
	shared := edits && rules.CandidateRules().Shared
	add(commit && edits && !shared, CapCommit)
	_, locks := As[SharedLocker](d)
	add(commit && shared && locks, CapSharedCommit)
	add(candidate, CapCandidate)
	add(confirm, CapConfirm)
	add(login, CapLogin)
	add(readOnly, CapReadOnly)
	add(detect, CapDetect)
	return out
}

// ExportInfo declares destination and source constraints independently of CLI workflows.
type ExportInfo struct {
	Protocols                          []string
	Extension, Kind, Format, FixedFile string
	RequireSource                      bool
}

// ExportDescriber optionally declares metadata required to plan safe exports.
type ExportDescriber interface{ ExportInfo() ExportInfo }

// ExportDetails returns optional export planning metadata through decorators.
func ExportDetails(d Driver) (ExportInfo, bool) {
	if descriptor, ok := As[ExportDescriber](d); ok {
		info := descriptor.ExportInfo()
		info.Protocols = slices.Clone(info.Protocols)
		return info, true
	}
	return ExportInfo{}, false
}
