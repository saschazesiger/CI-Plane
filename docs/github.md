# 🐙 GitHub

This page covers the GitHub App CI-Plane creates and its permissions, labels and sizes, how the runner differs from
`ubuntu-latest`, how to use your own runner image, and the limits per repository.

## 🧩 The GitHub App

CI-Plane talks to GitHub through a **private GitHub App** that it creates for you with GitHub's manifest flow
(**Repositories → Add repository or organisation**, or step 3 of the setup assistant):

1. You choose your personal account or an organisation (you must be an owner).
2. GitHub shows the prepared app, named `CI-Plane <random>` or `CI-Plane <organisation> <random>`. You choose
   **Create GitHub App**. GitHub hands CI-Plane the app's private key and webhook secret, which are stored encrypted.
3. You install the app on the repositories that should use CI-Plane.

The app sends one event, `workflow_job`, to `https://<your tunnel address>/webhook`. The tunnel has to exist first,
because GitHub only sends webhooks to an https address.

### Permissions

| | Organisation | Personal account |
|---|---|---|
| Actions | **write** | **write** |
| Metadata | read | read |
| Self-hosted runners (organisation) | **write** | |
| Administration (repository) | | **write** |
| Runners are registered on | the organisation | each repository |

*Actions: write* is what lets CI-Plane have GitHub run a job again whose worker was lost
([Reliability](reliability.md#-a-job-whose-worker-is-lost)). Pools do not use these apps: they have
[accounts for runners](pools.md#-accounts-for-runners) of their own. An app that was created by an earlier version of
CI-Plane only has *read*. To change it once: open the app on GitHub (*Settings → Developer settings → GitHub Apps →
Edit*), set **Actions** to *Read and write* under *Permissions & events*, save, and accept the new permission where
GitHub asks for it (the installation's page). Everything else works without it.

On an organisation, runners are registered on the organisation and join its **Default** runner group. Personal
accounts have no organisation-level runners, so CI-Plane registers them on each repository, which GitHub only allows
with *Administration: write*. That permission is wide (it covers the settings of the repository); if you can, use an
organisation.

### Why one app per account

A private app can only be installed on the account that owns it. One public app for everybody would let strangers
install it. So each account or organisation gets its own private app: one click to create, one to install. An app
only ever serves its owner: jobs and installations of other owners are ignored, even if someone makes the app public
on GitHub.

### Apps of accounts for runners

The GitHub accounts whose minutes [pools](pools.md#-accounts-for-runners) use get an app of their own, created on
the **Pools** page. It may read and start workflows (*Actions: read and write*, *Metadata: read*) and add the relay
workflow to the relay repository it is installed on (*Contents* and *Workflows: read and write*), and nothing else:
no webhook, no runners, no administration. CI-Plane runs no jobs of these accounts, and their repositories do not show
under **Repositories**.

### Choose repositories later

Repositories come and go with the installation. To add or remove some, choose **Choose repositories on GitHub** on
the **Repositories** page; CI-Plane hears about the change from GitHub and reads the list again every 30 minutes
anyway (**Read again from GitHub** does it at once).

### Remove an account

**Remove …** on the account's card makes CI-Plane forget the app and its keys; jobs of that account that were still
open are closed. GitHub has no API to delete an app, so CI-Plane then links to the app's settings page, where you
delete it under *Advanced*.

## 🏷️ Labels and sizes

A job is sent to CI-Plane with the label `ci-plane` in `runs-on`:

```yaml
runs-on: [self-hosted, ci-plane]          # standard
runs-on: [self-hosted, ci-plane, large]   # large
```

| Rule | |
|---|---|
| Needed | `ci-plane` (the *Label of CI-Plane* in the settings) |
| Allowed | `self-hosted`, `linux`, `x64`, and at most one size |
| Size | `large`; without one, the job is standard. `standard` may be named too, and the labels of earlier versions mean a size (`size-s`, `size-m`: standard; `size-l`, `size-xl`: large, by default) |
| Case | labels are compared without regard to case |
| Anything else | the job is *ignored* and the reason is shown under **Jobs**, for example *unknown label "gpu" in runs-on* |

Jobs without `ci-plane` are not CI-Plane's business and are not stored. Each runner registers with
`self-hosted, linux, x64, ci-plane, <size>` and the earlier labels of its size, so workflows written for an earlier
version keep running. GitHub gives a job to any idle runner that has all of its labels, so a standard job that names
no size may run on a large runner; a large job only ever runs on a large one.

What each size needs on a worker (free CPUs, memory) is edited under **Settings → Sizes** and applies from the next
job on. On a [pool](pools.md) the size chooses the machine.

## 🆚 Differences to `ubuntu-latest`

The default runner image is CI-Plane's own `ghcr.io/saschazesiger/ci-plane-runner` ([`runner/Dockerfile`](../runner/Dockerfile)):
GitHub's official [`ghcr.io/actions/actions-runner`](https://github.com/actions/runner) plus what jobs most often
install again on every fresh runner: build-essential, cmake, git and git-lfs, `docker compose`, jq, yq, zip, zstd, rsync, wget,
Python with pip and venv, the clients of PostgreSQL, MySQL and SQLite, shellcheck, network tools, kubectl, the GitHub CLI, age, ansible-core,
the AWS CLI, the system libraries of Chromium, Firefox and WebKit (so `playwright install` needs no
`--with-deps`), and the two newest LTS lines of Node and the two newest lines of Go. It is a small Ubuntu 24.04 image, not the large image of GitHub-hosted runners, and is rebuilt every night and with every
release, and only published when [its test](../runner/test.sh) passes, so its runner, Node and Go stay current. An installation that still had the bare official image as its runner image
uses this one after the update; an image of your own stays.

| | GitHub-hosted `ubuntu-latest` | CI-Plane |
|---|---|---|
| Preinstalled tools | hundreds (compilers, SDKs, browsers) | the C toolchain, Node, Go, a few CLIs and the browsers' libraries; install the rest in a step or use your own image |
| `setup-*` actions (Node, Go, Python, Java …) | work | work; the newest version of the two current lines of Node (LTS) and Go is there already, anything else is downloaded each time |
| Docker | the host's daemon | a daemon for this job only; `docker build`, `docker compose` and service containers work |
| Container jobs and service containers | yes | yes; service ports answer on `localhost` |
| Clean machine per job | yes | yes; nothing survives the job except what you push elsewhere |
| `actions/cache` and `type=gha` | GitHub's cache | the same cache, with copies [on the worker](workers.md#-cache) |
| Docker Hub pulls | GitHub's cache | through a pull-through mirror on the worker |
| CPU and memory | fixed by the runner type | memory by the size label; the same number of CPUs on every worker, 4 by default ([why](how-it-works.md#-the-same-environment-everywhere)) |
| Time limit | 6 hours | 6 hours by default (*A job may run at most* in the settings) |
| Architectures, systems | Linux, Windows, macOS, arm64 | Linux on x86_64 only |

## 🧱 Your own runner image

When every job installs the same tools, build them into an image. It must be built on CI-Plane's image or on the
official one, which provide `/home/runner`, `run.sh` and the user `runner`:

```dockerfile
FROM ghcr.io/saschazesiger/ci-plane-runner:latest

USER root
RUN apt-get update \
 && apt-get install -y --no-install-recommends postgresql-client \
 && rm -rf /var/lib/apt/lists/*
USER runner
```

Build it, push it to a registry the workers can reach, and enter it under **Settings → Runner → Runner image**.

- Workers pull the image as the user `ci-plane`. For a private registry, log in once on every worker:
  `sudo -u ci-plane docker login ghcr.io`.
  A [pool's](pools.md) machine cannot log in, so it can only use an image that needs no login.
- The janitor pulls the image again once a day. Use a tag you move (`:latest`, `:2`), and rebuild when a new runner
  version comes out: GitHub refuses runners that are too old.
- The first job after a change pulls the new image, which makes that start slower.

## 🚦 Limits per repository and account

On the **Repositories** page:

- **Only activated repositories take jobs.** A repository the app sees is not active until you choose it with
  **Activate new repository** on its account; the page lists only the active ones, each with **Deactivate**. Jobs of
  a repository that is not active, or of a switched-off account, are *ignored*.
- **Public repositories should not use CI-Plane.** The dialog warns before it activates one, and a repository that
  turns from private to public is deactivated. Anyone can open a pull request against a public repository, and its
  workflows would run that person's code on your workers; see [Security](security.md).
- **Parallel jobs** per repository and per account (0 means no limit). Jobs over the limit wait with
  *"Waiting: acme-labs/web is limited to 2 parallel jobs"*.

## ⚠️ Known limitations

- **Public repositories in an organisation.** Organisation runners join the **Default** runner group, which by
  default does not allow public repositories. Jobs of a public repository then stay queued while runners start and
  are removed again. To allow them, enable public repositories for the Default runner group under the
  organisation's *Settings → Actions → Runner groups*, and read [Security](security.md) first: never do this for
  repositories that run pull requests from forks.
- **Approvals and environments.** A job that waits for an approval gets no runner until it is approved and queued.
- **Many repositories.** With more than 30 repositories in one account, only those with a job in the last 48 hours
  are polled for missed jobs; webhooks still work for all.
