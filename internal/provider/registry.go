package provider

import "github.com/saschazesiger/CI-Plane/internal/model"

// Registry is the providers there are here. A nil one has none.
type Registry struct {
	list  []Provider
	kinds []About
	of    map[string]entry
}

type entry struct {
	Provider
	about About
}

// NewRegistry lists the providers in the order the interface shows them.
func NewRegistry(list ...Provider) *Registry {
	r := &Registry{list: list, of: map[string]entry{}}
	for _, p := range list {
		for _, a := range p.About() {
			r.kinds = append(r.kinds, a)
			r.of[a.Kind] = entry{p, a}
		}
	}
	return r
}

// All returns the providers.
func (r *Registry) All() []Provider {
	if r == nil {
		return nil
	}
	return r.list
}

// Kinds describes the kinds of pools there can be.
func (r *Registry) Kinds() []About {
	if r == nil {
		return nil
	}
	return r.kinds
}

// Of returns the provider that runs the pools of a kind, nil if none does.
func (r *Registry) Of(kind string) Provider {
	if r == nil {
		return nil
	}
	if e, ok := r.of[kind]; ok {
		return e.Provider
	}
	return nil
}

// About describes a kind. One that is not here has an empty description,
// whose texts still read well.
func (r *Registry) About(kind string) About {
	if r != nil {
		if e, ok := r.of[kind]; ok {
			return e.about
		}
	}
	return About{Kind: kind, RunNoun: "run", Counter: "its provider"}
}

// Pick picks a connection for a new pool: of its kind, one that sees
// the owner of its repository, else the first.
func Pick(list []model.Connection, p model.Pool) (model.Connection, bool) {
	var first model.Connection
	for _, c := range list {
		if c.Kind != p.Kind {
			continue
		}
		if c.Sees(p.Owner()) {
			return c, true
		}
		if first.ID == 0 {
			first = c
		}
	}
	return first, first.ID != 0
}
