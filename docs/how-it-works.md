# 🧭 How it works

This page covers the architecture of CI-Plane, the life of a job, how a worker or pool is chosen and what runs on a
worker.

CI-Plane is one process with one SQLite file. It listens for jobs on GitHub, decides where each one runs, starts a
runner there over SSH and removes it when the job is over.

```mermaid
flowchart LR
  GH[GitHub] -- "workflow_job webhook" --> CF[Cloudflare edge]
  U[You, anywhere] -- "Access login" --> CF
  CF -- tunnel --> CD
  L[You, local network] -- "password" --> UI

  subgraph M["CI-Plane container"]
    CD[cloudflared] --> TL["tunnel listener 127.0.0.1:8081"]
    UI["local listener :8080"]
    TL --> CORE
    UI --> CORE
    CORE["engine: scheduler, supervisor, reconciler"] <--> DB[("SQLite in /data")]
  end

  CORE -- "REST API" --> GH
  CORE -- SSH --> W1["Worker 1: Docker"]
  CORE -- SSH --> W2["Worker 2: Docker"]
```

## 🚪 Two doors

| Listener | Reachable from | Serves | Login |
|---|---|---|---|
| `:8080` | your local network | interface, API, first-run password, `/healthz` | admin password |
| `127.0.0.1:8081` | `cloudflared` inside the container only | `/webhook`: signed GitHub events. Everything else: interface and API | Cloudflare Access |

Because the tunnel has its own listener, CI-Plane always knows whether a request came from outside. Outside requests
need a valid Cloudflare Access token, which CI-Plane verifies itself; `/webhook` needs GitHub's signature. The first
password can only be set on the local listener. More in [Security](security.md#-the-two-listeners).

## 🔁 Life of a job

```mermaid
sequenceDiagram
  participant G as GitHub
  participant M as CI-Plane
  participant W as Worker
  G->>M: workflow_job queued
  M->>M: match labels, check limits, find free CPUs and memory
  M->>G: register a just-in-time runner
  M->>W: start Docker daemon + runner (SSH)
  W->>G: runner connects, takes a job
  G->>M: workflow_job in_progress (runner name)
  G->>M: workflow_job completed
  W-->>M: runner container exited
  M->>W: remove containers and volumes
  M->>M: release the memory, start the next queued job
```

1. **Queued.** A job is handled when its `runs-on` contains `ci-plane` and every other label is known
   (`self-hosted`, `linux`, `x64`, at most one size). A job with the `ci-plane` label that does not fit, or whose
   repository is not activated or whose account is switched off, is shown as *ignored* with the reason. Jobs for other runners are not
   stored at all.
2. **Placed.** The scheduler picks a worker or a pool ([below](#-choosing-a-worker)) and stores a runner for the
   job. Only this intent is written; nothing has happened on the worker yet.
3. **Started.** CI-Plane registers a just-in-time runner on GitHub (valid for one job) and starts two containers on
   the worker: a Docker daemon of its own and the runner.
4. **Running.** GitHub reports which runner took the job.
5. **Removed.** When the job is over, both containers and their volumes are deleted, and so is the registration on
   GitHub. Everything the job pulled, built or started lived inside its own Docker daemon, so nothing is left on the
   worker.

The end of a job is noticed three ways: the `completed` webhook, the runner container exiting, and the comparison
with GitHub. Any one of them is enough.

### Runners are not tied to jobs

GitHub gives a queued job to **any** idle runner that has all of the job's labels. CI-Plane starts one runner per
waiting job and designates it for that job, but GitHub may pair them differently. So CI-Plane tracks jobs and
runners separately and corrects the pairing when GitHub says who took what:

- A runner carries its size as a label, so a job that asks for `large` only ever lands on a large runner. A job
  without a size label is standard, but may land on a large runner too, since GitHub only checks that the runner has
  all of the job's labels.
- If another job takes a runner, the job it was meant for takes over that job's runner, or gets a new one.
- A runner nobody waits for is given to the next fitting job, or removed after a minute (at once when a job waits
  for room).

### States

| | States |
|---|---|
| Job | `queued` → `assigned` → `running` → `completed`, or `ignored` |
| Runner | `provisioning` → `starting` → `idle` → `busy` → `cleaning` → `removed` |
| Worker | `setup` → `online`; `unreachable`, `unhealthy`, `disk-full`; plus the switches *on/off* and *draining* |

Names are deterministic: `ci-plane-<installation>-<worker>-<id>`, where `<installation>` is six hex characters
chosen when the database was created. Every Docker object of a runner carries the label `ci-plane.runner=<name>`.
After a crash CI-Plane finds what it started by name and label, and finishes or undoes it.

## 🎯 Choosing a worker

**Sizes.** There are two sizes. A job is standard unless its `runs-on` names `large`. A size says what a job needs
on a worker: free CPUs and memory. On a [pool](pools.md) it chooses the machine instead.

| Size | Label | Free CPUs to start | Memory |
|---|---|---|---|
| standard | none needed | 4 | 8 GB |
| large | `large` | 8 | 16 GB |

The values are editable under **Settings**. The labels of earlier versions keep working as other names of a size
(by default `size-s` and `size-m` mean standard, `size-l` and `size-xl` mean large), and runners register with them
too. After an upgrade, the old default size and the smaller ones mean standard, the bigger ones mean large; large
takes the values of the largest old size, so no job gets less memory than before.

CPUs and memory are handled differently, because they fail differently. A job that gets too little CPU is slower; a job that
gets too little memory is killed.

- **CPU is measured.** A job starts on a worker that has the CPUs of its size free *right now*, and
  may then use more, up to the CPUs a job sees ([below](#-the-same-environment-everywhere)). Free is what the server
  really has idle, whatever keeps it busy: jobs of CI-Plane or anything else that runs there.
- **Memory is set aside by experience.** The memory of the size must be free for a job to start. What is then set aside
  is what jobs on this worker turned out to need, at least half the memory of the size, and more once the job uses
  more. Among the
  jobs the kernel takes memory last from those below the memory of their size. It is not the job's limit: a job may
  use more while the other jobs leave it room, up to three quarters of what the worker gives its runners. All runners of a worker
  together never get more than that ([Memory](#-memory)).

**Free CPUs.** Every five seconds a worker reports its CPU use. CI-Plane counts as busy the higher of that value and
its average over about a minute, so a server that only pauses between two steps does not look free. A worker offers
its CPUs and memory minus a reserve for the system: 10 % of both, and 1 GB of memory on top, by default.

```
free CPUs = CPUs × 90 % − busy CPUs − CPUs held for new runners
```

A runner that has just started causes no load yet. So that ten jobs arriving in the same second do not all land on
the same idle worker, a runner **holds** the CPUs of its size from the moment it is placed until its job begins. Then it lets go of them
evenly over two minutes (*A new runner holds its CPUs for* in the settings), while its real load builds up and shows
in the measurement. After that its real load counts, but at least half its size: a `large` job
that uses one CPU leaves the other seven to the next job.

Where each job has a slice ([Memory](#-memory)), the worker also reports what each runner uses. Then nothing is
counted twice, and one job cannot close a worker:

- Busy CPUs are the average of each runner and of everything else on the server, added up. When a job ends, its CPUs are
  free at once.
- A new runner holds only what it does not use yet: one that holds 4 CPUs and already uses 3 of them takes 4, not 7.
- A runner counts with at least half the CPUs of its size, however little it uses. A quiet job mostly waits for a
  download and works afterwards. Otherwise a server with a slow line would look the emptier the more jobs wait for that
  line, and take ever more of them.
- A job may use more CPUs than its size while nothing else wants them. The kernel shares CPUs evenly between jobs,
  so these **lent** CPUs are there for a new runner as soon as it asks. When no worker of any tier has the CPUs of the
  size idle, a job starts where they are lent:

```
free CPUs with lent ones = free CPUs + the CPUs jobs use beyond their sizes
```

So on a full worker every job still finds the CPUs of its size, and jobs wait only when those are really in use.

**Free memory.** Memory is counted twice, and the smaller value is what a job finds:

```
set aside  = memory × 90 % − 1 GB − the memory set aside for its runners
available  = memory available right now − 1 GB − memory set aside but not used yet
```

The memory of its size is set aside for a runner, or the most its job has needed so far if that is more. Once ten
runners ended on a worker, what the latest ones (up to 60, remembered over a restart) needed at most counts instead of the size: their average and
the usual distance from it on top, between half the memory of the size and all of it. The cache of files does not count, as the kernel takes it back. Without slices the worker cannot tell its
runners apart, and the memory of the size stays set aside for as long as the runner exists.

Available is what the server really has: other work on the server takes from it.

**Eligible** is a worker that is switched on, online (connected, healthy, enough free disk) and not draining, and
that has the free CPUs (idle ones first, lent ones only when no worker has them idle) and the free memory of the size.

**Order.** The lowest **tier** with room wins; inside a tier, the eligible workers and the pools with room
take turns: the one whose last runner is the longest ago is next. The runners in the store say whose turn it is, so a
restart does not start the round anew. Between two that never had a runner, a worker goes before a pool, and the less
busy worker before the other. Tiers let you fill
your own hardware first and use an expensive machine only as overflow. After a failed start, the job tries another
worker first.

**Pools.** A [pool](pools.md) is a source of runners CI-Plane does not run itself: GitHub-hosted runners, CircleCI,
Depot or another provider. It has a tier like a worker. Inside a tier it takes turns with the workers; a pool in tier 1 is used
before the workers of tier 2 (to use up free minutes first), and a pool in tier 9 only when no worker has room
(overflow). A pool has room while fewer runners than its limit are on it, its monthly budget is not used up, it is
not pausing after failed starts, and the job has waited as long as the pool asks. The budget of a pool of GitHub-hosted runners can
rest on GitHub's billing (dollars, the included minutes, or the budgets set on GitHub), which the engine reads every 15
minutes and keeps with the pool ([Budget](pools.md#-budget)).

**Priority.** Each worker has a CPU priority for its runners: *normal*, *low* or *background*. It decides who gets
the CPU when a server is busy, and makes it safe to add a server that mainly does other work.
[Workers](workers.md#-cpu-priority) has the details.

**Queue.** If no worker has the CPUs and memory free and no pool has room, the job waits, oldest first, within the limits of parallel jobs per repository and per
account. A small job may overtake a large one that does not fit yet. After five minutes of waiting, nothing overtakes
a job on a worker that could hold it once the runners there are done. A worker that is busy with other work only is
not kept free: that load may never end.

## 🧠 Memory

On a worker with systemd as Docker's cgroup driver on cgroup v2 (the default of current distributions), the
runners live in one cgroup, `ciplane.slice`, and each job in a cgroup of its own inside it,
`ciplane-<runner>.slice`. The job's cgroup holds both its containers and every container the job starts. Memory has
three levels:

| Level | Value (16 GB worker, defaults) | What the kernel does |
|---|---|---|
| All runners of the worker together | memory × 90 % − 1 GB: 13.4 GB | `MemoryMax` of `ciplane.slice`. The runners never take more; the server, its other services and Docker keep the rest. |
| One job | three quarters of that: 10 GB, at least the memory of its size | `MemoryMax` of the job's slice. A job that leaks memory is stopped here, before it can push the others down to their minimum. |
| The minimum of a job | the memory of its size | `MemoryLow` of the job's slice. When the runners together reach their limit, the kernel reclaims cache from jobs above their minimum first. |

Jobs do not swap (`MemorySwapMax=0`): swapping would only make a job slow instead of stopping it. So the minimum
protects what can be reclaimed (the files a job has read and written); memory a job holds cannot be taken back, only
freed by stopping a process.

When all runners together reach their limit, the kernel stops a process in the slice, normally the largest, which
may belong to a job below its minimum. The job fails, but not because of itself. The counters of the job's slice tell CI-Plane that the kernel stopped a
process of the job while no limit inside the job was reached, and it asks GitHub to run the job again
([Reliability](reliability.md)). The same holds when the whole server ran out of memory. A job that reaches its own
limit would only fail again; its timeline says so. When only a container the job started reached the limit the job
gave it, the timeline notes that, and it has no other effect. CI-Plane removes the job's slice with its containers.

On other servers (cgroup v1, the `cgroupfs` driver) there is no slice: the memory of the size is the limit of each
container, as it was before, and a job never gets more than that. When the kernel stops a process there, CI-Plane
does not know why; a runner that crashed with it counts as lost, as any crash does.

`ciplane.slice` belongs to all CI-Plane installations that use a server. Two of them on one server would set its
limit and priority each to their own values. Lowering the limit of the slice (a larger reserve in the settings, a
server that reports less memory) under running jobs can stop processes of jobs at once; they are run again. A job
slice whose removal failed is stopped by the janitor, at the latest after ten minutes.

## 🧱 On the worker

CI-Plane needs Docker and an SSH login on a worker, nothing else. It never installs an agent. All actions are plain
`docker` commands sent over one SSH connection per worker; a long-running command on the same connection streams
load, available memory and free disk every five seconds.

| Per job | |
|---|---|
| `<name>-dind` | `docker:dind`, privileged: the Docker daemon of this job only |
| `<name>-runner` | the runner image, unprivileged, sharing the network of its daemon (service ports answer on `localhost`) |
| `<name>-net` | the network of the job; the registry mirror and the job cache join it |
| `<name>-docker`, `-work`, `-run` | Docker data, the work directory and the daemon's socket, deleted with the job |
| `ciplane-<name>.slice` | the cgroup of the job, with its minimum and its limit of memory ([Memory](#-memory)); stopped with the job |

| Per worker, kept between jobs | |
|---|---|
| runner, `docker:dind` and `registry:2` images | pulled in advance and refreshed daily, so a runner starts in seconds |
| `ci-plane-externals-<image>` | a read-only copy of the runner's tools, shared by all jobs, which container jobs need |
| `ci-plane-mirror` | a pull-through cache for Docker Hub, emptied when it grows past half of the worker's cache limit |
| `ci-plane-cache-<version>` | the job cache: copies of entries of GitHub's Actions cache, and browsers of Playwright (volume `ci-plane-cache`) |
| `ciplane.slice` | the cgroup of all runners, which carries the memory limit of all of them and the CPU priority; where systemd is Docker's cgroup driver on cgroup v2 |

CI-Plane only creates and removes Docker objects named `ci-plane-*` that carry a `ci-plane.*` label. Whatever else
runs on the server is left alone.

On a pool's machine the relay workflow starts the same two containers with the same script, without the
caches, the slice with its memory limit and the CPU priority ([Pools](pools.md#-the-same-environment-everywhere)).

## 🟰 The same environment everywhere

A job should not notice which server it got. So whatever differs between servers and makes a job fail or behave
differently is set to one value:

| | On every machine |
|---|---|
| Image, tools, Docker | one runner image and one `docker:dind`. When a worker finds a newer one, the others pull it within minutes, not each on its own day |
| CPUs a job sees | 4 (*CPUs a job sees* in the settings; never fewer than its size asks for, 0 = all of the worker). Build tools and test runners start one process per CPU: on a server with 16 they would start four times as many as on one with 4. The job gets the CPUs the fewest other jobs have (`AllowedCPUs` of its slice); `nproc`, Node, Go, Java and the job's own containers count them. What reads `/proc/cpuinfo` or `/proc/stat` itself, like `os.cpus()` of Node, still finds all of them |
| Open files | 65 536 per process, also in the containers of the job |
| `/dev/shm` of the runner | 2 GB, which a browser needs; it counts as memory of the job only when used |
| Names | no search domain of the server: a short name does not resolve to something in its network |
| Kernel settings | inotify instances (8192) and watches (1 048 576), `fs.aio-max-nr`, `vm.max_map_count`, `kernel.keys.maxkeys` and `maxbytes`. Raised before a job if they are lower, never lowered |
| iptables | the modules of the older `iptables` are loaded, which images with it need and no container can load |

On a worker without slices (cgroup v1, the `cgroupfs` driver) a job sees all CPUs. On a pool it has those of the
machine: choose machines with 4 CPUs for the same number. Kernel version and CPU model stay those of the machine, as
does the most memory one job may use ([Memory](#-memory)). Kernel settings and modules last until the next reboot; no
file is written for them.

**No waiting for the disk.** The disk of a job is thrown away with it. So `fsync` and its relatives succeed at once in
the job's Docker daemon and all its containers (a seccomp profile): data reaches the disk when the kernel writes it.
Databases in tests, package managers and image pulls wait for little else on a busy server. Only a server that loses
power would lose that data, and the job with it. The runner itself and its steps are not touched.

## 📦 The cache of a worker

The runner tells every action of a job where GitHub's cache is. On a worker, the Node that the runner starts for an
action changes that address to the job cache, which passes every request on to GitHub and changes only one answer:
where to download an entry. That address then points to the worker.

```
action → job cache → GitHub: "may I read this entry?"       GitHub decides, by repository and branch
action ← job cache ← GitHub: "yes, at this signed address"  the job cache seals it into an address of its own
action → job cache: download   from the disk, if GitHub's storage confirms that the copy is current;
                               else from GitHub, onto the disk and to the job at the same time
```

- **A job reads what GitHub allows it to, and nothing else.** An address holds GitHub's own permission, sealed with a
  key only the job cache has. There is no way to hand the cache a copy: they only ever come from GitHub. (A hostile job
  that takes over the server is another matter, [as everywhere](security.md).)
- **Jobs at the same moment share one download.** Ten jobs of a matrix that start together download an entry once.
- **Failing means GitHub.** When the disk fails or is full, the download goes on from GitHub where it stopped. When
  the job cache does not run, a job is not told about it. On a pool there is none.
- **Updates do not interrupt jobs.** A new version starts next to the old one, which goes when its last job is done.
- **One limit per worker** ([Cache](workers.md#-cache)). The registry mirror can only be emptied as a whole and gets at
  most half; the job cache has the rest. It leaves 5 GB more free than *Least free disk* and looks every 3 seconds
  whether jobs have taken that space. If the disk still falls below *Least free disk*, the mirror is emptied too.

Uploads go to GitHub directly. Actions in job containers on Alpine, and actions that are containers themselves, use
GitHub's cache directly too. The job cache is part of the runner image, so an image of your own needs to be built on
CI-Plane's to have it.

**Browsers of Playwright.** `playwright install` downloads hundreds of megabytes, in every job whose workflow has no
cache entry for them yet: after an update of Playwright on a branch, that is every job. On a worker the variable
`PLAYWRIGHT_DOWNLOAD_HOST` points to the job cache, which downloads a build once from Playwright's servers and keeps
it like an entry. It fetches from those servers only, so a job cannot leave a build there for another one. When it
cannot serve a build, it sends the job on to Playwright's server. A workflow that sets the variable itself keeps its
own value; a job with `container:` does not get it and downloads from Playwright.

**Actions.** The runner image holds the archives of the most used actions, as GitHub's own machines do. The runner
still asks GitHub which commit a tag means, and downloads the action if it has no archive of exactly that commit.

**Builders.** BuildKit in a container (`docker/setup-buildx-action`) does not use the mirror of the Docker daemon. It
gets it through Buildx's default configuration (`~/.docker/buildx/buildkitd.default.toml`); a workflow that brings a
configuration of its own keeps that.

## 📐 Design decisions

- **A cache that only copies.** A cache of our own would have to decide itself which branch may read what, which is
  what keeps a pull request from poisoning the cache of the main branch. Asking GitHub every time costs a moment and
  leaves that decision where it is made for every other runner.
- **Registry mirror for Docker Hub only.** Docker's mirror setting does not apply to other registries such as GHCR.
  Docker Hub is where rate limits and repeated pulls hurt; other registries are pulled directly.
- **Accounts for runners apart from the repositories.** The app that starts the runs of a pool may only start
  workflows; the accounts whose minutes pools use never become accounts whose jobs CI-Plane runs. See
  [Pools](pools.md#-accounts-for-runners).
- **One GitHub App per account or organisation.** A private app can only be installed on the account that owns it,
  and a public app could be installed by strangers. See [GitHub](github.md#-the-github-app).
- **CPUs by number, not by time.** A limit on CPU time (`--cpus`) would slow jobs down in bursts, and programs would
  still start one process per CPU of the server. A job has four whole CPUs instead and shares them with other jobs
  when there are many. Most jobs use one to three; the few that could use more pay for behaving the same everywhere.
  Protecting the other work of a server is up to placing by measured load and the priority of the worker.
- **Memory as a minimum, not a limit.** A fixed limit per job has to be set for the job's largest moment, so most of
  the time memory sits set aside and unused, and few jobs fit on a worker. A minimum per job and one limit for all
  runners together let jobs share the memory, while the server stays safe. For the same reason a job that needs less
  than its size does not keep the rest from the next job. The price: when several jobs need much at
  once, one of them is stopped; it is run again. Setting the job's cgroup takes one short privileged container per
  job, and one to stop it. See [Memory](#-memory).
- **A slow check stays.** Webhooks are the fast path; once a minute CI-Plane compares its state with GitHub, and
  every five minutes it asks GitHub to redeliver failed webhooks. This is a safety net, not a way to run without
  the tunnel.

## 🛟 What keeps it running

Every pass of the engine compares what is with what should be and takes the next step. Steps can be repeated and
are stored before they are carried out, so a crash at any point is continued, not repaired by hand.
[Reliability](reliability.md) lists each failure and what happens.
