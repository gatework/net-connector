package driver

import (
	"fmt"
	"maps"
	"slices"

	"github.com/gatework/netops/v2/device"
)

// Registry is an ordered, immutable platform catalog. Its order is the
// classification priority: the first platform whose Classifier matches an
// identity wins. It implements netops inventory.Classifier.
type Registry struct {
	order []Driver
	byKey map[string]Driver
}

// NewRegistry retains immutable drivers in declaration order. Keys must be
// unique and non-empty. Nil drivers and invalid wrapper chains are rejected.
func NewRegistry(ds ...Driver) (*Registry, error) {
	r := &Registry{order: slices.Clone(ds), byKey: make(map[string]Driver, len(ds))}
	for _, d := range r.order {
		if !walk(d, nil) {
			return nil, fmt.Errorf("driver: invalid driver chain")
		}
		k := d.Platform()
		if k == "" {
			return nil, fmt.Errorf("driver: platform without a key")
		}
		if _, dup := r.byKey[k]; dup {
			return nil, fmt.Errorf("driver: duplicate platform %s", k)
		}
		r.byKey[k] = d
	}
	return r, nil
}

// Lookup returns the platform with key.
func (r *Registry) Lookup(key string) (Driver, error) {
	d, ok := r.byKey[key]
	if !ok {
		return nil, fmt.Errorf("%w: platform %q", ErrUnsupported, key)
	}
	return d, nil
}

// Platforms returns the keys in classification order.
func (r *Registry) Platforms() []string {
	out := make([]string, len(r.order))
	for i, d := range r.order {
		out[i] = d.Platform()
	}
	return out
}

// Drivers returns the platforms in classification order.
func (r *Registry) Drivers() []Driver { return slices.Clone(r.order) }

// Classify returns the first platform whose Classifier matches id.
func (r *Registry) Classify(id device.Identity) (string, bool) {
	n := id.Normalized()
	i := slices.IndexFunc(r.order, func(d Driver) bool {
		c, ok := As[Classifier](d)
		return ok && c.Match(n)
	})
	if i < 0 {
		return "", false
	}
	return r.order[i].Platform(), true
}

// WithAliases returns a new registry with inventory keys mapped to existing
// platforms. Canonical classification order and aliased capabilities are
// preserved. Alias targets must exist in the original registry.
func (r *Registry) WithAliases(aliases map[string]string) (*Registry, error) {
	drivers := r.Drivers()
	for _, key := range slices.Sorted(maps.Keys(aliases)) {
		d, err := r.Lookup(aliases[key])
		if err != nil {
			return nil, err
		}
		drivers = append(drivers, alias{Driver: d, key: key})
	}
	return NewRegistry(drivers...)
}

type alias struct {
	Driver
	key string
}

func (a alias) Platform() string { return a.key }
func (a alias) Unwrap() Driver   { return a.Driver }
