package sim

import (
	"context"
	"time"

	"github.com/saschazesiger/CI-Plane/internal/model"
	"github.com/saschazesiger/CI-Plane/internal/provider"
)

// Provider is a provider of pools whose runners run in the simulated world.
// It takes the description of real ones, and how they count.
type Provider struct {
	provider.Hosts // the world, as a rule
	World          *World
	Kinds          []provider.About
	Counts         func(provider.Counting) provider.Count
}

var _ provider.Reader = (*Provider)(nil)

// NewProvider creates a provider.
func NewProvider(w *World, counts func(provider.Counting) provider.Count, kinds ...provider.About) *Provider {
	return &Provider{Hosts: w, World: w, Kinds: kinds, Counts: counts}
}

// About implements provider.Provider.
func (p *Provider) About() []provider.About { return p.Kinds }

// Check implements provider.Provider: nothing keeps a simulated pool from
// working.
func (p *Provider) Check(context.Context, model.Pool) provider.Check {
	return provider.Check{Problems: []string{}}
}

// Usage implements provider.Reader.
func (p *Provider) Usage(ctx context.Context, pool model.Pool, year int, month time.Month) (model.PoolUsage, error) {
	return p.World.PoolUsage(ctx, pool, year, month)
}

// Count implements provider.Reader.
func (p *Provider) Count(c provider.Counting) provider.Count { return p.Counts(c) }
