# 🖥️ Workers

This page covers what a worker needs, what the setup command does line by line, tiers and pools, switching off and
draining, cleaning up and removing a worker.

A worker is a Linux server with Docker that runs the jobs. CI-Plane reaches it over SSH with a key of its own and runs
plain `docker` commands there. Nothing else is installed.

## 📋 Requirements

| | |
|---|---|
| CPU | x86_64 (amd64). Other architectures are refused when you connect: *"This server is aarch64; CI-Plane runs runners on x86_64 (amd64) servers only."* |
| System | Linux. The setup command is made for Ubuntu and Debian (an opt-in test covers Ubuntu 24.04 and Debian 13); it installs Docker with `get.docker.com`, which supports the common distributions. |
| Docker | A normal (rootful) Docker Engine that can run privileged containers and set memory limits. For jobs to share memory under one limit for all of them, and for a CPU priority other than *normal* to hold against everything on the server: cgroup v2 with systemd as Docker's cgroup driver, the default of current distributions. Installed by the setup command if missing. |
| SSH | An SSH server reachable from CI-Plane: on your network, over a VPN, or on a public address. Any port. |
| Internet | To pull images: `ghcr.io/saschazesiger/ci-plane-runner`, `docker:dind`, `registry:2`, and whatever your jobs pull. |
| Disk | The filesystem that holds Docker's data needs more than the threshold (15 GB by default) free, plus room for the jobs. |
| Root | Once, to paste the setup command. CI-Plane itself logs in as the user `ci-plane`. |

Size the machine for the jobs: a worker with 16 CPUs and 64 GB offers 14.4 CPUs and 56.6 GB after the default reserve
of 10 % and 1 GB. The memory of a size is set aside for each new job, so it takes seven standard jobs at once (8 GB
each) at most, and fewer when they really use more ([Memory](how-it-works.md#-memory)). CPUs are not
reserved: a job starts when the CPUs of its size are free at that moment, so how many jobs run side by side depends
on what they, and everything else on the server, really use. A worker with 8 CPUs offers 7.2 and cannot start a
`large` job (8 free CPUs) with the default values; that needs about 10 CPUs and 20 GB of memory, or a smaller
reserve. A size larger than any worker can give never starts there; its jobs wait with *"No worker is large enough
for …"*, or go to a [pool](pools.md) that has a machine for them.

A worker does not have to be a server of its own. See [CPU priority](#-cpu-priority) for servers that do other work.

## ➕ Add a worker

**Workers → Add worker** (or step 4 of the setup assistant):

1. **Run the setup command** as root on the server.
2. **Connect**: enter the address as CI-Plane reaches it and the SSH port. If the command has not run yet, CI-Plane
   tries again every 5 seconds until you choose **Stop trying**.
3. **Check and add**: CI-Plane shows the system, CPUs, memory, disk and the SSH host key. Compare the key with
   `ssh-keygen -lf /etc/ssh/ssh_host_ed25519_key.pub` on the server. Give it a name (unique, up to 40 characters) and
   a tier, and choose **Add worker**.
4. **Preparation** runs by itself: check Docker, pull the runner, Docker-in-Docker and mirror images, copy the runner
   tools into a shared volume, start the [caches](#-cache), run a test container. The page turns green when the
   worker is online. If a step fails, the page shows it with **Try again**.

A server that gets more (or fewer) CPUs, memory or disk later needs nothing: it reports them with its live values,
and CI-Plane plans with what it has from then on. The event *The server has … CPUs and … GB of memory now* says so.

The host key seen at the first connection is pinned. If it ever changes, CI-Plane refuses the server
([Troubleshooting](troubleshooting.md#-workers)).

## 📜 The setup command

The interface shows the command with this installation's public key built in. It is one line of the form
`sh -c '…'`, contains no secret, downloads nothing from CI-Plane, and every step may run twice. In order, it:

1. stops unless it runs as root;
2. installs Docker from `https://get.docker.com` if `docker` is missing (installing `curl` first with `apt-get`,
   `dnf` or `yum` if needed);
3. enables and starts Docker (`systemctl enable --now docker`, or `service docker start` without systemd) and waits
   up to 30 seconds for it to answer;
4. creates the group `docker` if it is missing and the user `ci-plane` (home directory, shell `/bin/sh`);
5. adds `ci-plane` to the group `docker` and sets its password field to `*`, so no password works but SSH keys do;
6. adds CI-Plane's public key to `~ci-plane/.ssh/authorized_keys` with the option `restrict` (no port forwarding, no
   agent forwarding, no terminal), unless it is there already;
7. sets the owner and the modes of `.ssh` (700) and `authorized_keys` (600), and restores SELinux labels where
   `restorecon` exists;
8. prints *"CI-Plane: this server is ready. Docker … runs and the user ci-plane may use it."*

Membership in the group `docker` is the only privilege the user gets, and it is equivalent to root on that server
([Security](security.md#-what-privileged-means)).

## 🪜 Tiers

Every worker has a tier from 1 to 9. CI-Plane fills the lowest tier first; inside a tier, everyone takes turns: the
next job goes to the worker or [pool](#pools) with room whose last job is the longest ago. So the jobs spread evenly
over a tier, and one that is full just misses its turn. A higher tier is only used when nothing in the lower tiers has
room: the CPUs and memory are taken, or all are switched off, draining or offline.

Use tiers to keep a machine for overflow: your own servers in tier 1, a rented or shared machine in tier 2.

### Pools

A [pool](pools.md) is a source of runners CI-Plane does not run itself: GitHub-hosted runners, CircleCI, Depot, or another
provider of GitHub Actions runners. Pools are added on the **Pools** page and show in their tier next to
the workers. Inside a tier, workers and pools take turns, so:

| Pool in | Is used |
|---|---|
| the tier of your workers | as often as each of them, for an even share |
| tier 1 | before the workers of tier 2 and up, for example to use up free minutes first |
| tier 9 | only when no worker has room: overflow, for example for jobs that have waited 3 minutes |

A pool can also wait until a job has waited a few minutes, run a limited number of runners at the same time, and stop
at a monthly budget of minutes. Setup and details: [Pools](pools.md).

On the **Workers** page, drag a row by its handle (or focus the handle and use the arrow keys) to
move a worker to another tier; **Edit** in a worker's side sheet changes its name and tier.

## ⏸️ Switch off and drain

| | New jobs | Running jobs | Use it for |
|---|---|---|---|
| **Switch off** (the switch in the row) | none | finish | taking a worker out for a while |
| **Drain** (in the side sheet) | none | finish | maintenance: drain, wait until it runs nothing, then work on it |

Both take effect at once and survive restarts. Switch on, or **Stop draining**, to take jobs again. A switched-off
worker raises no alerts.

## 🧹 Clean up

**Clean up** in a worker's side sheet runs the janitor at once: refresh the images once a day, remove superseded
images and runner tool volumes, keep the [cache](#-cache) inside its limit and make sure it runs. It
reports what it freed. The janitor runs by itself every ten minutes, and every five minutes while the disk is low
([Reliability](reliability.md#-the-janitor)).

Leftovers of runners (containers, volumes, networks) are removed by the engine, not by the janitor: right after each
job, and whenever a container shows up that no runner of this installation belongs to.

## 👋 Remove a worker

1. **Drain** it and wait until it runs nothing. (Removing a worker with runners asks for confirmation: waiting jobs
   start elsewhere, running jobs are lost.)
2. **Remove …** in its side sheet. CI-Plane forgets the worker and shows the remove command.
3. Run the remove command on the server as root. It:
   - removes every container, network and volume with a `ci-plane.runner` or `ci-plane.role` label (runners, the
     caches, the runner tools),
   - ends the processes of the user `ci-plane` and deletes the user with its home directory and key,
   - prints what it did. Docker and its images stay installed; remove them yourself if you no longer need them.

The remove command does not tell installations apart. If two installations of CI-Plane share the server, it removes
the runners and the user of both.

## 📦 Cache

Every job starts on an empty disk, so without a cache it downloads its dependencies again each time. A worker keeps
them: what `actions/cache` and the caches of `setup-node`, `setup-go` and the like restore, build layers with
`type=gha`, browsers of Playwright, and images of Docker Hub. Nothing changes in a workflow: the first job downloads,
the next ones on the same worker read from its disk.

**Edit** in a worker's side sheet sets how much it may hold:

| Cache | |
|---|---|
| **Automatic** (the default) | a tenth of the disk, at least 5 and at most 50 GB |
| **Choose the size** | from 2 GB |
| **Off** | every job downloads everything itself; what was kept is removed |

There is nothing else to look after. What was used longest ago goes first, and the cache gives way within seconds when
jobs need the disk, before the worker would stop taking jobs. So on a server that only runs jobs, the limit can be the
whole disk. A change takes effect at once. The side sheet shows how full the cache is
and how much did not have to be downloaded in the last 24 hours.

GitHub still decides what a job may read, by repository and branch, and its limits (10 GB per repository) still apply:
the worker only keeps copies ([how it works](how-it-works.md#-the-cache-of-a-worker)). If the cache fails, jobs
download from GitHub.

## 🎚️ CPU priority

A job may use up to the [CPUs a job sees](how-it-works.md#-the-same-environment-everywhere). Two things keep jobs from getting in the way of whatever else a server does:

1. **Jobs go where CPUs are free.** A job only starts on a worker that has the CPUs of its size idle at that moment.
   A server that is busy with its own work gets no jobs, without any setting.
2. **The CPU priority of the worker** decides who gets the CPU when the server becomes busy *after* a job started.
   Set it when adding a worker or under **Edit** in its side sheet. A change takes effect with the next runner that
   starts on the worker; jobs that run there at that moment follow, except when changing from or to *normal*.

| Priority | When the CPUs are contended | Use it for |
|---|---|---|
| **Normal** | Jobs compete like any other container. | Servers that only run jobs. |
| **Low** | All jobs together get a quarter of the weight of the rest of the server. | Servers with other work that tolerates some slowdown. |
| **Background** | Jobs only get CPU time nothing else wants. | Servers that mainly do other work: jobs use what is left over. |

A priority is not a limit: on an idle server a background job is as fast as any other. On a server that stays fully
busy, a background job that already runs gets close to nothing until the load ends, and may run into its time limit.

How it works: the containers of the runners are put into a cgroup of their own, `ciplane.slice`, at the top of the
hierarchy next to `system.slice` and `user.slice`; it also carries the memory limit of all runners together. Its weight therefore holds
against everything on the server, not only against other containers. *Low* is `CPUWeight=25` (everything else has
100), *background* is `CPUWeight=idle` (Linux 5.15 and systemd 252 or later; the lowest weight on older systems).
Containers that a job starts run inside the job's Docker daemon and so inside the same slice.

The slices are set through systemd (`systemctl set-property --runtime`), because systemd writes its own values back
over anything written into the cgroup directly. One short privileged container named `ci-plane-…-slice` calls
`systemctl` on the server: once per job, for the job's own slice, and once to stop it afterwards. Whenever a runner
starts, CI-Plane also reads the cgroup of `ciplane.slice`, and sets it the same way only if the priority or the memory
limit is not as wanted (the first time, and after a reboot). Nothing is written that survives a reboot.

| Server | What a priority does |
|---|---|
| cgroup v2 and systemd as Docker's cgroup driver | as described above |
| anything else (cgroup v1, the `cgroupfs` driver) | the runners get Docker's `--cpu-shares` only (256 for *low*, 2 for *background*), which ranks them below other containers and services, but not reliably below programs started in a login session |

Check with `docker info --format '{{.CgroupDriver}} {{.CgroupVersion}}'`; it should print `systemd 2`. If the
slices cannot be set on such a server, a runner of priority *normal* starts without them, as on a server without
systemd; with *low* or *background* the runner does not start and the job's timeline says why.

## 🔍 What CI-Plane sees

The side sheet of a worker shows its state and why, the CPUs taken (busy now and held for new runners), memory set aside and in use, disk, its CPU priority, Docker version, the
pinned host key, the latest runners and recent events.

| State | Meaning |
|---|---|
| `setup` | added, never connected |
| `online` | connected and healthy; takes jobs if switched on and not draining |
| `unreachable` | the SSH connection or the live values stopped; CI-Plane reconnects by itself |
| `unhealthy` | three runners in a row failed to start; tested every 30 seconds |
| `disk-full` | less free disk than the threshold |
