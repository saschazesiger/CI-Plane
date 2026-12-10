package demo

import (
	"context"
	"time"

	"github.com/saschazesiger/CI-Plane/internal/circleci"
	"github.com/saschazesiger/CI-Plane/internal/depot"
	"github.com/saschazesiger/CI-Plane/internal/engine"
	"github.com/saschazesiger/CI-Plane/internal/github"
	"github.com/saschazesiger/CI-Plane/internal/model"
	"github.com/saschazesiger/CI-Plane/internal/provider"
	"github.com/saschazesiger/CI-Plane/internal/sim"
)

// providers are the real providers as the interface knows them, with their
// runners in the simulated world.
func providers(w *sim.World) *provider.Registry {
	return provider.NewRegistry(
		&standin{sim.NewProvider(w, github.CountPool, github.PoolKinds()...)},
		&standin{sim.NewProvider(w, circleci.Count, circleci.Describe())},
		&standin{sim.NewProvider(w, depot.Count, depot.Describe())},
	)
}

// standin stands in for a provider: every token is the visitor's, and every
// repository is set up at once.
type standin struct{ *sim.Provider }

// Status implements provider.Hosts. A pool the visitor adds is there at
// once: nothing has to be reached.
func (s *standin) Status(id int64) engine.WorkerStatus {
	if !s.World.Status(id).Connected {
		s.World.Connect(id)
	}
	return s.World.Status(id)
}

// Connect implements provider.Connector.
func (s *standin) Connect(context.Context, string) (model.Connection, error) {
	return model.Connection{ExternalID: "mia-dev", Name: "Mia Dev", Scopes: []string{"gh/mia-dev"}}, nil
}

// Prepare implements provider.Preparer.
func (s *standin) Prepare(_ context.Context, p model.Pool, _ string) (model.Pool, error) {
	if field := s.Kinds[0].RepoOr; field != "" && p.Repo != "" {
		if p.Config == nil {
			p.Config = map[string]string{}
		}
		p.Config[field] = "gh/" + p.Repo
	}
	return p, nil
}

// Usage implements provider.Reader. Where the plan includes minutes, some of
// them are used by other things of the visitor.
func (s *standin) Usage(ctx context.Context, p model.Pool, year int, month time.Month) (model.PoolUsage, error) {
	u, err := s.Provider.Usage(ctx, p, year, month)
	if plan := s.Kinds[0].Plan(p.Plan); plan.IncludedMin > 0 {
		u.Plan, u.IncludedMin, u.IncludedUsedMin = plan.ID, plan.IncludedMin, 684
		u.PeriodEnd = time.Date(year, month+1, 1, 0, 0, 0, 0, time.UTC).UnixMilli()
	}
	return u, err
}
