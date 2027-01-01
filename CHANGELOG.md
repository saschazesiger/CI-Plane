# 📝 Changelog

All notable changes to CI-Plane. Versions follow [Semantic Versioning](https://semver.org/).

## Unreleased

- **Workers have a cache.** What jobs restore from GitHub's Actions cache (`actions/cache`, `setup-node`, `setup-go`,
  build layers with `type=gha`) stays on the worker, so the next job there has it at once; workflows stay as they are.
  Each worker has one limit for it and for the images of Docker Hub, automatic by default, under **Edit**
  ([Cache](docs/workers.md#-cache)). It replaces the setting *Registry mirror at most*.
- **Node and Go are in the runner image**: the two newest LTS lines of Node and the two newest lines of Go, where
  `setup-node` and `setup-go` find them without a download.
- **Larger runners of GitHub** count against the included minutes of a pool by their price, as GitHub does where the plan
  covers them, so a pool that may only use those can have one for large jobs.
- **Limits for watched files** (inotify) of a worker are raised before a job when they are too low for several jobs side
  by side. Before, jobs failed with *EMFILE: too many open files, watch* on servers that allow only 128.
- **Workers fill up by what jobs really use.** A worker now reports what each runner uses. A new runner no longer
  counts twice (with the CPUs it holds and the ones it already uses), a single job that takes every idle CPU no longer
  closes a worker for the others, and a job that needs less memory than its size leaves the rest to the next one
  ([Free CPUs and memory](docs/how-it-works.md#-choosing-a-worker)).
- **Many starts and cleanups at once** on a worker wait their turn instead of failing with *ssh: rejected: connect
  failed*, which could mark a busy worker as unhealthy.
- **Providers are modules.** GitHub-hosted runners, CircleCI and Depot each describe themselves, and the form, the
  budget, the usage and the checks of a pool work from that: every provider is added and edited the same way, and a
  new one is one package ([Providers](docs/providers.md)).
- **Connections** on the Pools page replace the separate lists of CircleCI accounts, organisations on Depot and
  GitHub accounts: connect one there or while you add a pool, rename it, replace its token, use it for several
  pools. Pools, tokens and budgets of earlier versions move over at the first start; going back to an earlier version
  after that needs a backup of the database from before.
- **Pools on Depot**: runners in sandboxes of [Depot](docs/pools.md#-depot), started with an API token alone: no
  repository, no GitHub App and no tunnel needed.
- **A tier is shared evenly.** Inside a tier, workers and pools with room take turns. Before, the workers went first, the
  least busy one at a time, and then the first pool until it was full. To keep a pool for overflow, give it a higher
  tier than your workers.
- **No limit is a choice of its own** in the budget of a pool, instead of an empty field for minutes, and a pool on
  Depot shows its cost and the minutes of the plan whatever its budget is.
- **Automatic updates** with Compose and systemd: `deploy/auto-update` pulls the newest image every night, recreates
  CI-Plane only when it changed, and goes back to the image before when the new one does not become healthy. See
  [Configuration](docs/configuration.md#automatic-updates).
- **CI-Plane's own runner image** `ghcr.io/saschazesiger/ci-plane-runner` is the new default: the official runner
  plus build-essential, a few CLIs (gh, jq, age, ansible-core, the AWS CLI) and the system libraries of Chromium,
  Firefox and WebKit, so jobs stop installing them with apt on every fresh runner. It is rebuilt with every release.
  An installation that had the bare official image as its runner image uses the new one after the update; an image
  of your own stays.
- **On the Z-Dash server.** The listeners, the sign-in, the guards, the live updates, the Cloudflare tunnel with its
  settings and Z-Dash itself now come from the Go module `github.com/saschazesiger/Z-Dash/server`; CI-Plane keeps its
  API, its database and its interface. Nothing to do on an update: the admin password and the sessions stay, and a
  tunnel set up before moves to the server's format at the first start, without a new setup. The tunnel's settings
  now show each step of a setup, offer to replace a DNS record or an Access application of the same name, repair
  with the stored token, and list the log; the Cloudflare login is the one-time PIN by e-mail.
  `CI_PLANE_TUNNEL_LISTEN` must be a loopback address (it is by default). The nightly workflow is now *Update Z-Dash
  server* (`go get …@main`) and starts the release.
- **Pools: runners of other providers** next to your workers. A pool runs runners on GitHub-hosted machines, on
  Blacksmith or on any other provider of GitHub Actions runners, through a small workflow in a private repository
  of yours. It has a tier like a worker, so it can be the overflow when your servers are full, or go first to use
  up free minutes. Each pool has a limit of runners, an optional budget of minutes per month that CI-Plane counts
  itself, and pauses with growing waits (1 minute to 12 hours) when its starts fail. A job finds the same
  containers there as on a worker. See [Pools](docs/pools.md).
- **Two sizes instead of many**: *standard*, and *large* with the label `large`. The labels of earlier sizes
  (`size-s`, `size-m`, ...) keep working: an upgrade turns the default size and smaller ones into standard and the
  bigger ones into large.
- **Jobs are placed by the measured CPU load** of the workers instead of by reserved CPUs. A worker that is busy,
  with jobs or with anything else that runs on it, gets no new jobs.
- **No CPU limits.** The CPUs of a size are now what must be free on a worker for a job to start. A running job may
  use every CPU nothing else wants. Memory is reserved and limited as before.
- **CPU priority per worker** (*normal*, *low*, *background*), so that servers which do other work can be workers:
  in the background, jobs only get CPU time nothing else wants.
- **Interface on Z-Dash 3** (formerly Dashboard-Style 2.2), vendored in `web/vendor/z-dash/`. Tones and sizes are
  option classes now (`ds-tone-*`, `ds-sm`), the page loads the minified build, and the binary embeds only the
  files the page loads. The nightly update workflow is now *Update Z-Dash* and runs the project check.
- New setting *A new runner holds its CPUs for* (120 seconds): over how long a runner whose job just began lets go
  of the CPUs of its size, until only its real load counts.
- **A job whose worker is lost runs again on another worker.** When GitHub fails a job because its worker went
  offline or its runner was killed, CI-Plane has GitHub re-run that job, up to twice. New apps ask for *Actions:
  write* for this; existing apps need that permission changed once on GitHub.
- **Public repositories are off by default**, and a repository that becomes public is switched off.
- More self-healing: a runner whose containers came up just before a restart of CI-Plane is kept instead of
  started again; runners that were starting on a worker that goes offline move after 30 seconds without counting
  against it; a runner that exits without a job backs off; no runners are started for an account while GitHub
  refuses them; jobs of an uninstalled app wait and expire instead of being retried for ever; every open job is
  asked about in turn, however many there are; registrations are deleted even while a worker is unreachable.
- The janitor no longer removes an image that was on a server before CI-Plane pulled the same tag.
- Fewer GitHub API requests: the list of runners is asked for with ETags.
- Existing databases are upgraded when CI-Plane starts. Existing workers keep the priority *normal*.

## 0.1.0

First release.

- Ephemeral, just-in-time GitHub Actions runners on your own Linux servers, one per job, each with its own Docker
  daemon, removed with everything they created.
- Scheduling by size labels (`size-s` to `size-xl`, editable), tiers and the largest free share of CPU and memory;
  limits of parallel jobs per repository and account.
- Durable by design: every step is stored before it runs, a check against GitHub every minute, redelivery of failed
  webhooks, recovery from restarts, unreachable and unhealthy workers, and orphaned runners.
- Workers over SSH with a one-line setup command; a registry mirror for Docker Hub and a janitor per worker.
- One private GitHub App per account or organisation, created from the interface with GitHub's manifest flow.
- Public access only through a Cloudflare Tunnel with Cloudflare Access as the login, set up from the interface.
- Web interface on Dashboard-Style with a five-step setup assistant, live updates, job timelines, light and dark.
- Demo mode on simulated GitHub, Cloudflare and workers.

The flows against GitHub and Cloudflare are tested against simulated APIs; a complete end-to-end run against real
accounts is still to be confirmed.
