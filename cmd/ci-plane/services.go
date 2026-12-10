package main

import (
	"context"
	"net/http"

	"github.com/saschazesiger/CI-Plane/internal/api"
	"github.com/saschazesiger/CI-Plane/internal/circleci"
	"github.com/saschazesiger/CI-Plane/internal/depot"
	"github.com/saschazesiger/CI-Plane/internal/engine"
	"github.com/saschazesiger/CI-Plane/internal/github"
	"github.com/saschazesiger/CI-Plane/internal/node"
	"github.com/saschazesiger/CI-Plane/internal/provider"
	"github.com/saschazesiger/CI-Plane/internal/secret"
	"github.com/saschazesiger/CI-Plane/internal/store"
)

// Services are the real connections to GitHub, the workers and the providers
// of pools; the Cloudflare tunnel belongs to the Z-Dash server.
type Services struct {
	Forge   engine.Forge // GitHub, as the engine needs it
	Fleet   engine.Fleet // the workers, as the engine needs it
	Workers api.Workers  // the workers, as the interface needs them
	GitHub  api.GitHub   // the GitHub Apps
	// Providers run the runners of the pools.
	Providers *provider.Registry
	// Webhook builds the handler for GitHub's webhooks on the tunnel listener.
	Webhook func(onJob func(engine.JobEvent) error) http.Handler
	Run     []func(ctx context.Context) // background loops, run until shutdown
}

// buildServices constructs the real services. publicURL is the tunnel's
// address while it is connected, "" otherwise.
func buildServices(st *store.Store, box *secret.Box, publicURL func() string, logf func(string, ...any)) (Services, error) {
	nodes, err := node.New(st, box, logf)
	if err != nil {
		return Services{}, err
	}
	gh := github.New(st, box, logf)
	return Services{
		Forge: gh, Fleet: nodes, Workers: nodes, GitHub: gh, Providers: providers(gh, st, box, publicURL, logf),
		Webhook: gh.WebhookHandler,
		Run:     []func(context.Context){nodes.Run, gh.Run},
	}, nil
}

// providers are the providers of pools, in the order the interface shows
// them. This is the one place to add one (docs/providers.md). Their machines
// start a runner with the script of a worker.
func providers(gh *github.Service, st *store.Store, box *secret.Box, publicURL func() string, logf func(string, ...any)) *provider.Registry {
	relay := github.NewRelay(gh, publicURL)
	relay.Script = node.HostedStartScript

	circle := circleci.New(st, box, publicURL, logf)
	circle.Script = node.HostedStartScript
	circle.WriteFile = relay.WriteFile // its config goes into the repository of a pool

	sandboxes := depot.New(st, box, logf)
	sandboxes.Script = node.HostedStartScript

	return provider.NewRegistry(relay, circle, sandboxes)
}
