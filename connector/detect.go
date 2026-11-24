package connector

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/gatework/net-connector/driver"
	"github.com/gatework/net-connector/terminal"
	"github.com/gatework/netops/device"
	"github.com/gatework/netops/failure"
)

// probeTimeout bounds one detection probe.
const probeTimeout = 30 * time.Second

// Detect finds the platform of dev, whose Platform may be empty, from a
// live session: it logs in once with the union of the registry's login
// dialogues and prompts, then sends each distinct probe of the platforms
// that declare a Detector, in registry order, until one recognizes the
// output. Probes are read commands; a device rejecting one just moves on.
// The credential is still sent at most once.
func (d *Dialer) Detect(ctx context.Context, dev device.Device) (string, error) {
	drivers := d.o.Registry.Drivers()
	g, err := detectGrammar(drivers)
	if err != nil {
		return "", failure.Wrap(failure.CodeInternal, "connector: detect", err)
	}
	release, err := d.slots.acquire(ctx, dev.Mgmt.String())
	if err != nil {
		return "", err
	}
	defer release()
	hooks := chain(d.o.Hooks)
	op := Operation{Kind: OpDetect, Device: dev.Clone(), Platform: dev.Platform}
	start := d.o.Now()
	var platform string
	if err = hooks.before(ctx, op); err == nil {
		platform, err = d.detect(ctx, dev, g, drivers)
	}
	hooks.after(ctx, op, outcome(err, nil, d.o.Now().Sub(start)))
	return platform, err
}

func (d *Dialer) detect(ctx context.Context, dev device.Device, g terminal.Grammar, drivers []driver.Driver) (string, error) {
	t, err := d.login(ctx, dev, g, &tracker{dev: dev.Clone(), hooks: d.o.Hooks, op: OpDetect})
	if err != nil {
		return "", err
	}
	platform, err := detect(ctx, t, drivers)
	return platform, errors.Join(err, closeError(t.Close()))
}

func detect(ctx context.Context, t *terminal.Session, drivers []driver.Driver) (string, error) {
	var probes []string
	for _, drv := range drivers {
		if dt, ok := driver.As[driver.Detector](drv); ok && !slices.Contains(probes, dt.DetectProbe()) {
			probes = append(probes, dt.DetectProbe())
		}
	}
	for _, probe := range probes {
		r, err := t.Run(ctx, terminal.Command{Text: probe, Timeout: probeTimeout})
		if err != nil {
			return "", err
		}
		if !r.OK() {
			continue
		}
		out := r.Text()
		for _, drv := range drivers {
			if dt, ok := driver.As[driver.Detector](drv); ok && dt.DetectProbe() == probe && dt.Detect(out) {
				return drv.Platform(), nil
			}
		}
	}
	return "", failure.New(failure.CodeUnsupported, "connector: detect").Because("unknown_platform")
}

// merged collects grammar fragments once each.
type merged struct {
	g    terminal.Grammar
	seen map[string]bool
}

func (m *merged) once(kind, key string) bool {
	k := kind + "\x00" + key
	if m.seen[k] {
		return false
	}
	m.seen[k] = true
	return true
}

func (m *merged) rules(platform string, in []terminal.Rule, out *[]terminal.Rule) {
	for _, r := range in {
		if m.once("rule", r.Pattern) {
			r.Name += "_" + platform // names stay unique across vendors
			*out = append(*out, r)
		}
	}
}

func (m *merged) exprs(kind string, in []string, out *[]string) {
	for _, e := range in {
		if m.once(kind, e) {
			*out = append(*out, e)
		}
	}
}

func (m *merged) sigs(kind string, in []terminal.Signature, out *[]terminal.Signature) {
	for _, sg := range in {
		if m.once(kind, sg.Pattern) {
			*out = append(*out, sg)
		}
	}
}

// detectGrammar merges the dialects enough to log in and read: every
// login dialogue, prompt, pager, error and question; no preparation, no
// privilege escalation, no automatic answers beyond pagers and banners.
func detectGrammar(drivers []driver.Driver) (terminal.Grammar, error) {
	m := &merged{seen: map[string]bool{}}
	g := &m.g
	for _, drv := range drivers {
		dg, p := drv.Grammar(), drv.Platform()
		for _, pr := range dg.Prompts {
			if m.once("prompt", pr.Expr) {
				g.Prompts = append(g.Prompts, pr)
			}
		}
		m.rules(p, dg.Login.Banner, &g.Login.Banner)
		m.rules(p, dg.Login.Expired, &g.Login.Expired)
		m.rules(p, dg.Pager, &g.Pager)
		m.exprs("user", dg.Login.Username, &g.Login.Username)
		m.exprs("pass", dg.Login.Password, &g.Login.Password)
		m.exprs("question", dg.Questions, &g.Questions)
		m.exprs("async", dg.Async, &g.Async)
		m.exprs("redact", dg.Redact, &g.Redact)
		m.sigs("failed", dg.Login.Failed, &g.Login.Failed)
		m.sigs("locked", dg.Login.Locked, &g.Login.Locked)
		m.sigs("error", dg.Errors, &g.Errors)
		g.Login.Timeout = max(g.Login.Timeout, dg.Login.Timeout)
	}
	return *g, g.Validate()
}
