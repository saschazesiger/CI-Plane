# 🔌 Providers: how a pool gets its machines, and how to add one

This page is for developers. It covers what a provider of [pools](pools.md) is in the code, what it has to do, and
the steps to add one.

A **provider** is one Go package that starts runners somewhere else: on GitHub-hosted machines, on CircleCI, on
Depot. It **describes itself** and implements one interface. The engine, the HTTP API, the storage and the interface
work from that description and know no provider by name, so a new one needs no change in any of them.

```mermaid
flowchart LR
  M["cmd/ci-plane/services.go<br/>providers(): the list"] --> R[provider.Registry]
  G[internal/github<br/>relay workflow] --> M
  C[internal/circleci] --> M
  D[internal/depot] --> M
  N[your package] -.-> M
  R --> E[internal/engine<br/>when a pool takes a job, budget, pauses]
  R --> A[internal/api<br/>checks and saves pools and connections]
  A --> W[web/app<br/>builds the form and the sheet]
```

| Package | Does |
|---|---|
| [`internal/provider`](../internal/provider/provider.go) | the contract: `Provider`, `About`, `Registry`, the count of a month |
| `internal/engine` | chooses the pool, stores the intent, calls `Start`, `List` and `Remove`, keeps the budget, pauses after failures |
| `internal/api` | checks a pool against the description (plan, fields, machines, budget), keeps the tokens as connections |
| `web/app/pool-dialog.js`, `connections.js`, `pool-sheet.js` | the form, the connections and the sheet, built from the description |
| `internal/sim`, `internal/demo` | stand-ins with the real descriptions, for tests and the demo |

## 🧩 What a provider does

Required, `provider.Provider`:

| Method | Does | Must |
|---|---|---|
| `About` | describes its kinds of pools | never change a `Kind`: it is stored with the pools |
| `Start` | starts a runner from a `RunnerSpec` | be safe to repeat: first remove what is left under the same name. Wrap an error that says nothing about the pool (network, rate limit) in `provider.Passing`, so the pool does not pause for it |
| `List` | lists its runners, running or ended | list only its own, and say *running* when it cannot ask: nothing is lost because a provider does not answer |
| `Remove` | ends a runner and removes everything of it | return nil if nothing is left |
| `Status` | whether the provider answers | never block |
| `Check` | says what keeps a pool from working | speak to the person: what is wrong and what to do |

Optional, each an interface of its own that the rest of CI-Plane finds by itself:

| Interface | For a provider that |
|---|---|
| `Connector` | is used with an API token (`About.Connection`). `Connect` checks a token and says whose it is; CI-Plane keeps it encrypted as a **connection** that pools share, and the provider reads it with `provider.Token` |
| `Preparer` | sets something up when a pool is added or moved, like a project |
| `Reader` | counts its usage itself: `Usage` reads a month, `Count` turns the latest reading and the runners since into the numbers the budget and the interface use |
| `Validator` | has a rule for its pools that the description cannot say |
| `Webhook` | has machines that ask CI-Plane for their runner, at `/webhook/<Path>` on the tunnel. That address is open to the internet: the provider checks itself who asks |

`About` holds all that a person sees or chooses: names and texts, the form of the token, plans, fields of the
provider's own, how machines are written, the budgets it can keep, how long a runner may live. Its fields are
explained in [`provider.go`](../internal/provider/provider.go). What a pool keeps is the same for every provider: a
connection, a plan, machines, a budget, and a `Config` of text values for the provider's own fields and for what
`Prepare` learned.

## ➕ Add one

1. **Write the package** `internal/<name>/`: `about.go` with the description, and the calls to the provider next to
   it. [`internal/depot`](../internal/depot/depot.go) is the simplest complete example: a token, no repository, no
   webhook.
2. **Start the runner with CI-Plane's script.** `node.HostedStartScript` starts the same two containers as on a worker
   and reads the runner's configuration from its input or environment. The configuration is a secret: never in a
   command line, a log or an event.
3. **Make it end by itself.** The machine must stop after its runner, when no job came, and when CI-Plane is away. Nobody
   should pay for a forgotten machine.
4. **Add it to the list** in `providers()` in [`cmd/ci-plane/services.go`](../cmd/ci-plane/services.go), and to the
   demo in `internal/demo/providers.go`. That is all the wiring there is.
5. **Test it** against a fake of the provider's API, as `internal/depot/depot_test.go` does: a start that is
   repeated, an answer that gets lost, a refused token, a runner that ends badly, a provider that is down. Its `Count`
   gets a table of its own. A live test behind a build tag (`live_test.go`) runs a real job by hand.
6. **Document it** in [Pools](pools.md): how to set it up, what it costs, what to know.

A provider whose machines run GitHub Actions jobs by a `runs-on` label needs no package: it is one more description in
`PoolKinds()` in [`internal/github/pools.go`](../internal/github/pools.go), with its default labels.
