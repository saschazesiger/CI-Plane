# 🔒 Security

This page covers the trust model of CI-Plane, the two listeners and the login, how secrets are stored, what
privileged containers mean for your workers, the resource limits of a job, and how to harden an installation.

To report a vulnerability, see [SECURITY.md](../SECURITY.md).

## 🤝 Trust model

CI-Plane runs code from your repositories on your servers. It is built for **repositories you trust**:

- Each job gets a **privileged** Docker-in-Docker container. A job can therefore become root on the worker, read
  everything on it, and reach everything the worker can reach on the network.
- The user `ci-plane` on a worker is in the group `docker`, which is equivalent to root on that worker. Whoever
  controls CI-Plane controls its workers.
- Jobs on the same worker are separated by containers, not by virtual machines. A hostile job can see or disturb
  the others.

So:

- **Never connect public repositories that accept pull requests from forks.** A pull request from a stranger would
  run with root on your worker.
- Connect only repositories whose every writer you would give root on the workers.
- Keep workers away from data and networks that jobs must not reach. A dedicated server or VM per trust level is
  the simple answer.
- Untrusted code, multi-tenant use and GitHub's public-repository use cases are **not supported**.

## 🚪 The two listeners

| Listener | Default | Who reaches it | How you are signed in |
|---|---|---|---|
| local | `:8080` | your network (published by `docker run -p` / Compose) | admin password |
| tunnel | `127.0.0.1:8081` | `cloudflared` inside the container only | Cloudflare Access, checked by CI-Plane |

- **The first visitor of the local address sets the admin password.** There is no setup code, by design. Open the
  interface right after the first start, and do not publish port 8080 to the internet before the password is set (or
  ever). `docker run -p 8080:8080` and the shipped `docker-compose.yml` publish the port on **all** interfaces of the
  host; bind it to one address if you want less, for example `-p 192.168.1.10:8080:8080`.
- The first password can only be set on the local listener, never through the tunnel.
- The local listener answers only to IP addresses, single-label names, and names ending in `.localhost`, `.local`,
  `.lan`, `.internal`, `.home.arpa`, `.home`, `.intranet` and `.ts.net`. Other names must be listed in
  `CI_PLANE_HOSTS`. This stops DNS rebinding: a website you have open cannot point its own name at your CI-Plane and
  talk to it from your browser.
- The local listener speaks plain HTTP. The password and the session cookie cross your network unencrypted; use it on
  a network you trust, or reach CI-Plane through the tunnel.
- Through the tunnel, every request except `/webhook` needs a Cloudflare Access token. CI-Plane verifies it itself
  (RS256 signature against the team's keys, issuer, audience of the application, expiry, and an allowed e-mail),
  so a request that somehow bypassed Access is still refused with *403*. A signed-in Access user has full admin
  rights.
- `/webhook` accepts only `POST`s signed (HMAC-SHA256) with the webhook secret of the GitHub App that sent them. A
  delivery is handled once, and events about jobs older than seven days are ignored.
- `/webhook/relay`, below `/webhook` and so also without Access, hands a run of the relay workflow of a pool the
  configuration of its runner and the script that starts its containers ([Pools](pools.md#-security)). It accepts
  only an OIDC token of GitHub Actions (RS256 against GitHub's published keys, issuer, CI-Plane's own address as
  audience, expiry) from CI-Plane's relay runner workflow pinned to the tag `relay-v2`, called by the relay workflow
  on the default branch of the pool's relay repository, matched by repository id and started by the app that dispatched
  the runner, and
  hands each configuration to one run, one attempt, only.
- `/webhook/circleci`, likewise without Access, hands the job of a pipeline of a [pool on CircleCI](pools.md#-circleci)
  its runner. It accepts only an OIDC token of CircleCI (RS256 or ES256 against the keys CircleCI publishes for the
  organisation of the pool's project, issuer, CI-Plane's own address as audience, expiry) of that project, from the
  pipeline CI-Plane triggered for the runner, not a rerun with SSH nor a job with a context, whose config CircleCI
  reports to be CI-Plane's unchanged and without a setup workflow, of a project without environment variables, and
  hands each configuration to one job only.
- [Pools on Depot](pools.md#-depot) need no address for anybody: CI-Plane starts the runner in the sandbox itself,
  through Depot's API.

## 🔑 Login and sessions

- The admin password has at least 10 characters and is stored as an Argon2id hash.
- Login attempts are counted per client address **before** the password is checked. Five attempts are free; then
  each further attempt waits 30 seconds, doubling up to 15 minutes. A success clears the count.
- Sessions last 30 days, survive restarts, and only the SHA-256 of their token is stored. The cookie is `HttpOnly`
  and `SameSite=Strict`.
- Changing the password signs out every other browser. `CI_PLANE_ADMIN_PASSWORD` sets a new password at start and
  signs out everybody; remove the variable afterwards, or it does that on every start.
- Requests that change something must carry a header only the interface sends and, if the browser names an origin,
  come from the same host. Pages are served with a strict Content Security Policy and may not be framed.

## 🔐 Secrets at rest

The GitHub Apps' private keys, webhook secrets and client secrets, the tokens that read the billing of personal
accounts and the budgets of enterprises for [pools](pools.md#-reading-githubs-billing), the API tokens of
CircleCI and Depot for pools, the Cloudflare API token, the tunnel token, and
CI-Plane's SSH private key are encrypted with AES-256-GCM before they go into the database.

The key is `secret.key` in the data directory, created on first start (`/data/secret.key`, mode 600), or the value
of `CI_PLANE_SECRET_KEY` (32 bytes in base64, `openssl rand -base64 32`). With the key file next to the database,
the encryption protects a copy of the database, not the whole volume. To keep them apart, move the key into
`CI_PLANE_SECRET_KEY`:

```sh
docker exec ci-plane cat /data/secret.key          # this value becomes CI_PLANE_SECRET_KEY
```

Start the container with `-e CI_PLANE_SECRET_KEY=<that value>`, then delete `/data/secret.key`. The value must stay
the same forever: with another key, the stored secrets cannot be decrypted, and CI-Plane reports
*"secret: cannot decrypt (was the secret key changed?)"*.

Secrets never go into logs, events or command lines. The runner's just-in-time configuration reaches the worker on
standard input and is written into the runner container's environment file without ever appearing in a command line.
Into a sandbox on Depot it goes as a variable of that script, which neither the job nor the logs on Depot show.

## 🧨 What privileged means

| Container | Privileged | Why |
|---|---|---|
| `…-dind` | **yes** | a Docker daemon needs it to create namespaces, cgroups and networks |
| `…-runner` | no | but it has the inner daemon's socket, so it can start privileged containers there |
| `ci-plane-mirror` | no | the registry mirror |
| `ci-plane-cache-…` | no | the job cache: no capabilities, read-only but for its volume, not root |

A privileged container has all capabilities and the host's devices. Code that controls it can load kernel modules,
mount the host's disks and leave the container. That is why the trust model above is not optional.

## 📏 Resource limits

**Memory** of all runners of a worker together is limited by the cgroup `ciplane.slice` (`MemoryMax`): by default the
worker's memory minus 10 % and 1 GB. Each job has a cgroup of its own inside it, for both its containers and whatever
it starts, which may use up to three quarters of that and keeps the memory of its size as a minimum (`MemoryLow`).
Whatever a job does, the server keeps its reserve. On a server without the slice (cgroup v1, the `cgroupfs` driver), the memory of the size is
the `--memory` limit of each container instead; the worst case there is twice the size, when both are full at once.
See [How it works](how-it-works.md#-memory).

**CPU** is not limited: a job may use every CPU of the worker that nothing else wants. What protects the other work
of a server is the placement (a job only starts where the CPUs of its size are idle) and the
[CPU priority](workers.md#-cpu-priority) of the worker. The priority guards against load, not against an attack: a job runs
privileged and can change anything on the worker, its priority included.

Where the slices are used, CI-Plane starts one more kind of privileged container on the worker, `ci-plane-…-slice`:
for about a second, sharing the host's process namespace, to run `systemctl` on the server. Once per job it sets the
job's cgroup (`MemoryMax`, `MemoryLow`, `MemorySwapMax`) and once it stops it; `ciplane.slice` (`CPUWeight`,
`MemoryMax`) only when its cgroup does not show these values yet (the first time, after a reboot, and when the priority
or the memory of the worker changed), and the [limits for watched files](how-it-works.md#-the-cache-of-a-worker) only when
they are too low. It runs fixed commands with no input from a job. It needs
no right the SSH user does not already have through Docker.

Disk is not limited per job. A worker under the free-disk threshold takes no jobs until space is back.

## 🛡️ Hardening

- Run CI-Plane on a machine only admins can reach, and bind port 8080 to the interface you use.
- Prefer an organisation over a personal account: the app then needs no *Administration* permission on repositories.
- Activate only the repositories that need CI-Plane, and remove the app from repositories on GitHub that should never use it.
- Keep `CI_PLANE_SECRET_KEY` outside the data volume and its backups.
- Use dedicated workers. Do not run other services on them that jobs must not reach.
- Keep Docker on the workers and the CI-Plane image up to date.
- Compare the SSH host key when you add a worker; CI-Plane pins it and refuses the server if it changes.
- Keep the list of Cloudflare Access e-mails short, and remove people when they leave.

## 🧾 What CI-Plane holds

| Where | What |
|---|---|
| CI-Plane container | runs as the unprivileged user `ciplane` (uid 10001), needs no Docker socket |
| `/data` | the SQLite database (jobs, events, settings, encrypted secrets) and `secret.key` |
| each worker | the user `ci-plane` with CI-Plane's public key (option `restrict`: no forwarding, no terminal) |
| GitHub | one private app per account; runners named `ci-plane-*` |
| Cloudflare | the tunnel, a DNS record, two Access applications and their policies |
