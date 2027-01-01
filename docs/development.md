# 🛠️ Development

This page covers the layout of the code, how to build and test it, the demo mode, how to regenerate the screenshots
and GIFs, and how the vendored design system is updated. The rules for changes are in [AGENTS.md](../AGENTS.md).

## 🗂️ Layout

| Path | What |
|---|---|
| `cmd/ci-plane/` | `main`: reads the environment, wires the packages together, runs the two listeners |
| `internal/model/` | domain types, settings and their defaults, label matching |
| `internal/store/` | SQLite (WAL); the only place with SQL |
| `internal/secret/` | encryption at rest (AES-256-GCM) |
| `internal/engine/` | the scheduler and supervisor; defines `Forge` (GitHub) and `Fleet` (workers) |
| `internal/provider/` | the contract of the [providers](providers.md) of pools; `internal/circleci/`, `internal/depot/` and the relay of `internal/github/` implement it |
| `internal/sim/` | `Forge`, `Fleet` and providers in memory: tests and demo mode |
| `internal/node/` | workers over SSH: the setup and remove commands, Docker scripts, live values, janitor |
| `internal/github/` | GitHub Apps: manifest flow, tokens, just-in-time runners, webhooks, redelivery |
| `internal/api/` | HTTP API, login, live updates (server-sent events); `services.go` holds the contracts |
| `internal/demo/` | demo mode on the simulator, with stand-ins for GitHub, Cloudflare and workers |
| `web/` | the interface: `index.html`, `app/*.js`, `theme.css`, `app.css`, embedded into the binary |
| `scripts/screenshots.mjs` | the screenshots and GIFs of the documentation |
| `docs/` | this documentation; `docs/images/` is generated |

Dependencies are the standard library, `golang.org/x/crypto` (SSH, Argon2) and `modernc.org/sqlite` (no cgo).

## 🔨 Build

Go 1.27 or newer:

```sh
go build ./... && go vet ./...
go build -o ci-plane ./cmd/ci-plane
docker build -t ci-plane:dev .        # the image: the binary, cloudflared (pinned by version and checksum), alpine
```

The version shown in the interface is set with `-ldflags "-X main.version=v0.1.0"` (the release workflow passes the
tag as the build argument `VERSION`).

## 🧪 Tests

```sh
go test ./...                         # everything; the engine tests take about half a minute
go test -race ./internal/engine/      # slower; run it before changing the engine
```

| Package | Covers |
|---|---|
| `internal/engine` | scheduling, tiers, limits, every failure in [Reliability](reliability.md), restarts mid-step, 60-job runs; all on the simulator |
| `internal/github` | manifest flow, tokens, runners, webhooks and signatures, redelivery, against a fake GitHub API |
| `internal/circleci`, `internal/depot` | starting, following and counting runners against a fake API; `live_test.go` by hand against the real one |
| `internal/node` | SSH against an in-process SSH server, parsing, the scripts |
| `internal/api`, `store`, `model`, `secret`, `demo` | the HTTP API and login, storage, label matching, encryption, the demo |

Two tests in `internal/node` need Docker and are skipped unless switched on:

```sh
# Starts and removes real runners on the local Docker daemon and asserts that nothing is left.
CI_PLANE_DOCKER_TEST=1 go test -run 'TestDocker|TestJanitor' -v ./internal/node/

# The same with a runner image that is not published yet: push it to a registry Docker can reach, and name it.
#   docker build -f runner/Dockerfile -t localhost:5000/runner:dev . && docker push localhost:5000/runner:dev
CI_PLANE_TEST_RUNNER_IMAGE=localhost:5000/runner:dev CI_PLANE_DOCKER_TEST=1 go test -run 'TestDocker|TestJanitor' -v ./internal/node/

# Pastes the setup command into clean privileged Ubuntu 24.04 and Debian 13 containers with sshd,
# installs Docker from get.docker.com, connects over SSH like CI-Plane does, then runs the remove command.
CI_PLANE_SETUP_TEST=1 go test -run TestSetupOnFreshServer -v ./internal/node/
```

The tests share the names of a real worker (the caches, the runner tools): do not run them on a server that is one.

All pull images and need internet; the setup test takes several minutes.

The interface has no build step. Before a change to `web/`, check it against Z-Dash's rules and check that
the vendored copy is untouched (needs Node for the first command):

```sh
go mod download github.com/saschazesiger/Z-Dash/server
ZD="$(go list -m -f '{{.Dir}}' github.com/saschazesiger/Z-Dash/server)/zdash/dist"
rm -rf web/.z-dash && cp -R "$ZD" web/.z-dash && chmod -R u+w web/.z-dash
node web/.z-dash/tools/check-project.mjs --config web/ds-check.json
node web/.z-dash/tools/check-theme.mjs web/theme.css --with web/.z-dash/themes/dark.css
```

CI (`.github/workflows/ci.yml`) runs the verification, `go vet`, `go test -race ./...` and a Docker build. The
release workflow pushes `ghcr.io/saschazesiger/ci-plane:latest` (and the same image as `edge`) from every push to
`main`, and `X.Y.Z` and `X.Y` plus a GitHub release from a tag `vX.Y.Z`; a tag never moves `latest`.

## 🎭 Demo mode

```sh
CI_PLANE_DEMO=1 go run ./cmd/ci-plane
```

Open <http://localhost:8080>. The real engine and interface run against the simulator: a few accounts, repositories
and five workers, jobs queued at a natural rhythm, now and then an incident. Nothing real is touched; there is no
login and no tunnel listener.

| Variable | |
|---|---|
| `CI_PLANE_DEMO_FRESH=1` | start empty, as on a first run, with the login on, to click through the setup assistant |
| `CI_PLANE_DEMO_SEED=n` | another set of accounts, workers and history (default 1) |
| `CI_PLANE_DEMO_SPEED=n` | run faster or slower, 0.1 to 100 (default 1) |
| `CI_PLANE_DEMO_FREEZE=1` | stop moving after about ten seconds, for screenshots |

In the assistants, a worker address that contains `fail` or `offline` does not answer, and a Cloudflare subdomain
that contains `broken` fails at the DNS step, so the error paths can be tried. The pages that play GitHub's part are
served under `/demo/`. The demo's setup and remove commands are short stand-ins, not the real ones.

## 📸 Screenshots and GIFs

Everything in `docs/images/` comes from `scripts/screenshots.mjs`. It builds CI-Plane, starts the demo on ports
18080 to 18082, drives Chromium with Playwright and writes the images. Install Playwright outside the repository and
point `NODE_PATH` at it; GIFs need `ffmpeg` on the `PATH` (or `FFMPEG=/path/to/ffmpeg`):

```sh
npm install --prefix /tmp/pw playwright@1.63.0
/tmp/pw/node_modules/.bin/playwright install chromium
NODE_PATH=/tmp/pw/node_modules node scripts/screenshots.mjs              # everything, about two minutes
NODE_PATH=/tmp/pw/node_modules node scripts/screenshots.mjs stills       # or one part: stills, setup, live
```

| Part | Demo | Writes |
|---|---|---|
| `stills` | frozen, seed 1 | `overview.png` (the hero, 1440 wide), `overview-dark.png`, `jobs.png`, `jobs-timeline.png`, `workers.png`, `repositories.png`, `settings.png`, `phone-overview.png`, `phone-workers.png` |
| `setup` | fresh, speed 3 | `setup-1-password.png` … `setup-5-try.png`, `setup.gif` (the assistant end to end) |
| `live` | running, speed 3 | `live.gif` (overview and jobs while jobs move) |

The GIFs are made from screenshots taken in a loop rather than a screen video: lossless frames of a flat interface
give much smaller, sharper GIFs. Waits play six times faster. Keep each GIF under about 3 MB and look at every picture
before you commit it. `KEEP_TMP=1` keeps the frames for inspection.

## 🎨 The Z-Dash server and design system

CI-Plane runs on the [Z-Dash](https://github.com/saschazesiger/Z-Dash) server, the Go module
`github.com/saschazesiger/Z-Dash/server` (its `docs/server.md`). It brings the two listeners, the sign-in (the admin
password on the local address, Cloudflare Access through the tunnel), the guards, the live updates, the Cloudflare
tunnel with its settings page, and Z-Dash 3 itself, served at `/z-dash/`; the shell at `/z-dash/server/` draws the
sign-in, the account and the tunnel and password settings. CI-Plane registers its own API on it
(`internal/api`), keeps its own database (the server keeps its password, sessions and tunnel in CI-Plane's `kv`
table, `store.ServerKV`), and its look lives in `web/theme.css` (tokens) and `web/app.css` (layout glue).
`web/ds-check.json` says the project is written for major version 3.

The workflow `.github/workflows/update-z-dash-server.yml` takes the module's `main` once a day, runs the checks
and `go test ./...`, commits `go.mod` and `go.sum` and starts the release. By hand:

```sh
go get github.com/saschazesiger/Z-Dash/server@main && go mod tidy
go test ./...
```
