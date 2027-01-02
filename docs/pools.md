# 🏊 Pools: runners of other providers

This page covers pools: what they are and when to use one, the providers, how a runner starts on a pool, the setup,
tiers, the budget, the pause after failures, what it costs and what can go wrong.

A **pool** is a source of runners that CI-Plane does not run itself: machines of GitHub, of Blacksmith, of any
other provider whose machines run GitHub Actions jobs by a `runs-on` label, of CircleCI
([below](#-circleci)), or of Depot ([below](#-depot)). CI-Plane starts a runner there through a
small workflow in a private repository of yours, the **relay repository**; on CircleCI through a pipeline, and on
Depot directly, without a repository. The job's workflow stays as it is: the job
keeps its labels (`ci-plane`, maybe `large`), and GitHub gives it to the runner CI-Plane started, like to any runner
with those labels.

To the scheduler a pool is one more worker with a tier. Pools and the GitHub accounts whose minutes they use have a
page of their own, **Pools**; the **Workers** page shows the pools in the order of use, next to the workers. Use one
to:

- **take the overflow** when your own workers are full, so jobs do not wait for long;
- **use up free minutes first**, for example the minutes included in your GitHub plan, before your own workers;
- run jobs while you have **no worker at all**, or while all of them are being worked on.

## 🧩 Providers

| Provider | Machine for standard jobs | Machine for large jobs | To know |
|---|---|---|---|
| **GitHub-hosted runners** | `ubuntu-latest` | none by default: enter the label of a [larger runner](https://docs.github.com/en/actions/reference/runners/github-hosted-runners) of your plan, if you have one | Uses the Actions minutes of the relay repository's owner. While the runner starts, CI-Plane removes the tools GitHub installs on the machine (Android, .NET, Swift, Haskell, the tool cache): no job sees them, and the free disk grows from 13 to about 40 GB. |
| **Depot** | sandbox `2x8` (2 CPUs, 8 GB) | sandbox `4x16` (4 CPUs, 16 GB) | CI-Plane starts the runner in a sandbox through Depot's API: no repository, no GitHub App and no tunnel needed ([below](#-depot)). Uses the sandbox minutes of the organisation on Depot. |
| **CircleCI** | resource class `medium` (2 vCPUs, 7.5 GB) | resource class `large` (4 vCPUs, 15 GB) | Not a provider of GitHub Actions runners: CI-Plane starts the runner through a pipeline of a CircleCI project instead of the relay workflow ([below](#-circleci)). Uses the credits of the project's organisation. |
| **Blacksmith**, **another provider** (only pools of earlier versions) | a `runs-on` label of the provider | a `runs-on` label, or none | Work like a pool of GitHub-hosted runners, on machines of a provider of GitHub Actions runners, which bills its own minutes. Blacksmith works in organisations only, with [its GitHub App](https://docs.blacksmith.sh/blacksmith-runners/overview) installed. |

Every provider is a module of its own that describes what a pool on it needs; the form, the budget and everything
else on this page work from that ([Providers](providers.md), also for how to add one). A machine that runs the relay workflow must have Docker, `curl` and `jq`, as GitHub-hosted Ubuntu machines and Blacksmith's do.

## 🔁 How a runner starts on a pool

```mermaid
sequenceDiagram
  participant G as GitHub
  participant M as CI-Plane
  participant R as Relay workflow (relay repository, machine of the pool)
  M->>M: the pool has room, its tier comes first
  M->>G: register a just-in-time runner (as always)
  M->>G: start ci-plane-relay.yml in the relay repository (runner name, machine)
  G->>R: run it on the pool's machine
  R->>M: POST /webhook/relay with the run's OIDC token
  M->>R: the runner's configuration and the start script
  R->>R: start the job's Docker daemon and the runner container
  R->>G: the runner connects and takes the job
  G->>M: workflow_job in_progress, completed
  R-->>G: the runner exits, the run ends
  M->>G: remove the registration; stop the run if it still runs
```

1. **Pick.** The scheduler chooses the pool by its tier ([below](#-tiers)). The job's timeline says *Pool … chosen
   (tier …, … of … runners in use); starting the runner … on a … machine through …*.
2. **Start.** CI-Plane registers the runner like any other, stores its configuration encrypted, and starts the relay
   workflow `.github/workflows/ci-plane-relay.yml` of the relay repository with the runner's name and the label of
   the machine. That file only calls the relay runner workflow of CI-Plane's own repository
   ([`.github/workflows/ci-plane-relay-runner.yml`](../.github/workflows/ci-plane-relay-runner.yml)), pinned to the
   tag `relay-v2`. The run's title is the runner's name.
3. **Collect.** The run shows CI-Plane its OIDC token at `https://<your address>/webhook/relay` and gets the runner's
   configuration and the script that starts its containers ([Security](#-security)).
4. **Run.** The script starts the same containers as on a worker ([below](#-the-same-environment-everywhere)). GitHub
   gives the job to the runner.
5. **End.** The runner exits after its job and the run ends. A runner that gets no job within 20 minutes stops by
   itself, so it does not use minutes while CI-Plane cannot remove it. CI-Plane lists the runs of the relay workflow
   like the containers of a worker: a run that ended is a runner that ended. Registration and run are removed as for
   any other runner.

In the interface, such jobs run on the pool as their worker.

## 🧰 Set up a pool

**Add pool** asks where the runners run, **GitHub-hosted runners**, **CircleCI** or **Depot**, and only what that
provider needs: a repository they start from, an API token, or both. Everything else happens by itself, with defaults
you can change under **More settings**. For [CircleCI](#-circleci) and [Depot](#-depot) see below; for
GitHub-hosted runners:

1. **Create a private repository** for the relay, for example `acme/ci-plane-relay`, in the account whose minutes
   the pool should use. Its owner pays the minutes. It must be private: its runs show the names of your runners. It
   may be empty.
2. **Connect the account** under **Pools → Connections → Connect → GitHub account**
   ([below](#-accounts-for-runners)): GitHub shows the app CI-Plane prepared, you create it and install it on the
   relay repository only. The dialog offers this too when it has no repository to show.
3. **Add a pool** on the **Pools** page: choose GitHub-hosted runners and the repository. CI-Plane names the pool
   after the repository's owner and commits `.github/workflows/ci-plane-relay.yml` to its default branch
   ([`internal/github/relay-workflow.yml`](../internal/github/relay-workflow.yml)). **More settings** holds the
   [fields](#-fields), already filled in:

   | Setting | Default |
   |---|---|
   | Machines | `ubuntu-latest`; none for large jobs |
   | Tier, use | 9, for jobs that have waited 3 minutes |
   | Runners at the same time | 5 |
   | Budget | an organisation: only the included minutes; a personal account: no limit (GitHub lets no app read its billing) |

4. **Check** says *Ready*, or what is still missing: the tunnel, the app's permission, or a disabled workflow.

An app of an account for runners created before CI-Plane added the workflow itself cannot commit the file: **Add
the workflow on GitHub** opens GitHub's editor with it filled in. Pools of Blacksmith and other providers of GitHub Actions runners, which earlier versions offered, keep
working and can still be changed.

The workflow needs CI-Plane's public address, which the [Cloudflare tunnel](cloudflare.md) provides; while the tunnel
is down, only pools on Depot take jobs. Requests to `/webhook` and below pass Cloudflare Access without a login, so nothing has
to change there.

One pool serves jobs of all your accounts and repositories. Runners are registered where the job is, as always: on
its organisation, or on its repository for a personal account, through the app of the
[repository integration](github.md#-the-github-app). The account for runners only starts the relay workflow.

## 🔑 Connections

What your pools use is listed under **Connections** on the Pools page, once for all pools:

| Connection | For | What it is |
|---|---|---|
| Organisation on Depot, CircleCI account | pools of that provider | an API token |
| GitHub account | pools that start from a repository | an app of its own on GitHub ([below](#-accounts-for-runners)) |

Connect one there, or enter the token when you add the first pool; the next pool can use the same. CI-Plane asks the
provider whose a token is, keeps it encrypted and never shows it again. The pencil renames a connection or replaces
its token, with another one of the same owner; entering a token of an owner that is connected already replaces it too.
Its pools are tried again at once then. A connection that pools use cannot be removed.

## 👥 Accounts for runners

An **account for runners** is a GitHub account or organisation whose Actions minutes pools use. It is kept apart
from the [repository integration](github.md#-the-github-app), the accounts whose jobs CI-Plane runs:

| | Repository integration (**Repositories**) | Account for runners (**Pools**) |
|---|---|---|
| What for | jobs arrive, runners are registered | runners of pools are started there |
| Permissions of its app | *Actions*, *Metadata*, self-hosted runners or *Administration* | *Actions: read and write*, *Metadata: read*, *Contents* and *Workflows: read and write* to add the relay workflow; on an organisation also *Administration: read-only*, to read the [billing](#-reading-githubs-billing) |
| Webhook | `workflow_job` | none |
| Its repositories | listed under **Repositories**, their jobs run on CI-Plane | listed under **Pools** only; CI-Plane runs none of their jobs |

So you can connect any number of accounts to use their minutes, also accounts whose repositories never use CI-Plane,
without giving CI-Plane more than the right to start one workflow there and to add it to the relay repository, the
only repository the app is installed on. An app created before CI-Plane added the workflow itself lacks *Contents*
and *Workflows*: give them to it on GitHub (*Settings → Developer settings → GitHub Apps → Edit → Permissions &
events*, both *Read and write* under *Repository permissions*) and accept them on its installation, or add the
workflow by hand. Each gets its own private app, created with
the same two clicks as the integration's ([why one app per account](github.md#why-one-app-per-account)). Its
repositories are read again every 30 minutes, or at once with the refresh button of the account; it has no webhook
to say so.

**The two are kept apart.** The repositories of the repository integration are for the jobs CI-Plane runs, and only
for them; pools start their runners, commit their files and read their billing only through accounts for runners,
and offer only their repositories. A pool of an earlier version that used an app of the repository integration takes
no jobs and says so, until an account for runners sees its repository: then it moves there by itself, at the next
reading of that account's repositories, with the token that reads its billing, and a pause after failed starts ends.
An account that a pool uses cannot be removed: choose another repository for the pool, or remove the pool, first.

## ⭕ CircleCI

CircleCI runs no GitHub Actions jobs, but its machines run anything, so a runner of CI-Plane can run there too. The
job notices nothing: the runner is registered with GitHub as on any other pool, and starts in the same two containers
with the same script, its own Docker daemon and the runner image of the settings
([below](#-the-same-environment-everywhere)). GitHub gives it the job by its labels.

```mermaid
sequenceDiagram
  participant G as GitHub
  participant M as CI-Plane
  participant C as CircleCI (project of the pool, machine executor)
  M->>G: register a just-in-time runner (as always)
  M->>C: trigger a pipeline (runner name, CI-Plane's address, resource class)
  C->>M: POST /webhook/circleci with the job's OIDC token
  M->>C: is this pipeline's config CI-Plane's, unchanged?
  M->>C: the runner's configuration and the start script
  C->>C: start the job's Docker daemon and the runner container
  C->>G: the runner connects and takes the job
  G->>M: workflow_job in_progress, completed
  C-->>M: the workflow succeeded: the runner ended
  M->>G: remove the registration; cancel the workflow if it still runs
```

**Set it up**

1. **Create a private repository** for it, for example `acme/ci-plane-circleci`, in an account for runners
   ([above](#-set-up-a-pool)); it may be empty. Its organisation on CircleCI must be connected to GitHub through
   GitHub OAuth (slugs like `gh/acme/...`), as a CircleCI organisation of a GitHub account is by default.
2. **Add a pool** on the **Pools** page: choose CircleCI and the repository. The first time, enter a personal API
   token of CircleCI (*User Settings → Personal API Tokens*): it becomes a [connection](#-connections), with the
   organisations on CircleCI it sees. There can be several, one per person of CircleCI, for example yours and a
   colleague's whose organisation has credits of its own. A pool uses the one that sees the organisation of its
   repository (`gh/<owner>`), or the first one; the dialog lets you choose another.
3. CI-Plane commits its config as `.circleci/config.yml` to the repository
   ([`internal/circleci/config.yml`](../internal/circleci/config.yml)), sets the repository up as a project on
   CircleCI, and reads the project's ids. A repository with a CircleCI config of its own is left as it is: use one of
   its own for CI-Plane. A push to it starts nothing: the config's only workflow runs when CI-Plane names a runner.
4. **Check** says *Ready*, or what is still missing.

Give the project **no environment variables** and leave *dynamic config* off: a project with either gets no runners
([Security](#-security)).

The repository may be the one of a pool of GitHub-hosted runners too: each pool has its own file there, the relay
workflow starts only when CI-Plane dispatches it, and the config's workflow only when CI-Plane names a runner. A
commit of either file starts a pipeline on CircleCI that runs nothing and costs no credits.

**Defaults**, under **More settings**: resource classes `medium` (2 CPUs, 7.5 GB) and `large` (4 CPUs, 15 GB), tier 9
for jobs that have waited 3 minutes, 5 runners, the Free plan and a budget of the 30,000 credits a month it has.

**Fields of a pool on CircleCI** (the others are those of every pool, [below](#-fields); the budget is in runner
minutes or in credits of CircleCI, [below](#-budget))

| Field | Default | Meaning |
|---|---|---|
| Repository | | The private repository with CI-Plane's config, set up as a project on CircleCI. |
| Project, pipeline definition, branch | filled in by CI-Plane | Only for a project you set up by hand, for example one connected through CircleCI's GitHub App. |
| Plan | Free | Free, Performance or Scale: how long a job may run there, 1, 3 or 5 hours. CI-Plane ends the runner 10 minutes earlier, as a job that ran too long. |
| Machine for standard and large jobs | `medium`, `large` | Resource classes of CircleCI's [machine executor](https://circleci.com/docs/reference/configuration-reference/#machine-executor-linux), like `medium`, `large`, `xlarge`, `2xlarge`, or `arm.large` for an image of ARM. |

**What to know**

- **Time.** CircleCI ends a job after 1 hour on the Free plan, 3 on Performance, 5 on Scale. Choose the plan in the
  pool: a job that runs longer is ended by CI-Plane shortly before, and not run again.
- **Credits.** Each runner is a job on a machine of CircleCI, billed in credits by the minute and resource class
  (`medium` 10 a minute, `large` 20), from the moment the machine starts until the runner exits: about a minute more
  than the job, plus the pull of the images. A runner that gets no job within 20 minutes stops by itself. A budget in
  credits stops the pool before they are used up ([Budget](#-budget)); once CircleCI blocks its jobs anyway, the
  pool [pauses](#-when-a-pool-fails).
- **Terms of use.** Running the runner of another CI on CircleCI's machines is not forbidden in so many words by its
  acceptable use policy, but the terms of service apply: read them for your plan.
- **The pipelines are what containers are on a worker.** CI-Plane follows the workflow of each runner's pipeline: a
  workflow that succeeded is a runner that ended, one that failed or was cancelled a runner that ended badly. A
  pipeline without workflow three minutes after it was triggered never ran CI-Plane's config: the pipeline's errors
  on CircleCI say why.
- **Security.** The job proves with its OIDC token of CircleCI who it is
  ([Security](#-security)). Whoever may push to the project's repository can change `.circleci/config.yml`, but a
  pipeline that runs a changed config gets no runner; neither does one of a project with environment variables.
- **Changing the provider or the project** of a pool waits until no runner is on it: its runners are removed where
  they were started.

## 📦 Depot

A **sandbox** of [Depot](https://depot.dev/docs/sandboxes/overview) is a machine of its own, a microVM with Docker,
that Depot's API hands out within seconds. CI-Plane starts one per runner and runs the runner in it, in the same two
containers with the same script as on a worker ([below](#-the-same-environment-everywhere)). GitHub gives it the job
by its labels, as everywhere.

```mermaid
sequenceDiagram
  participant G as GitHub
  participant M as CI-Plane
  participant D as Depot (sandbox)
  M->>G: register a just-in-time runner (as always)
  M->>D: create a sandbox under the runner's name
  M->>D: run the start script in it, with the runner's configuration
  D->>D: start the job's Docker daemon and the runner container
  D->>G: the runner connects and takes the job
  G->>M: workflow_job in_progress, completed
  M->>G: remove the registration
  M->>D: end the sandbox
```

Nothing on Depot ever calls CI-Plane. So such a pool needs no repository, no GitHub App of Depot and no public
address: it goes on while the Cloudflare tunnel is down.

**Set it up**

1. **Create an API token** of your organisation on Depot: [its settings](https://depot.dev/orgs/_/settings), **API
   Tokens**. It must be one of the organisation; the token of a project (`depot_project_…`) may only build images. Depot
   names the organisation of a token only by its projects, so there must be one (a new organisation has *default*).
   CI-Plane shows the organisation by its id, as it stands in the addresses of its pages on Depot, until you give the
   connection a name.
2. **Add a pool** on the **Pools** page: choose Depot, enter the token, and choose your plan on Depot, which Depot
   does not tell CI-Plane. The token becomes a [connection](#-connections) that more pools can use, for
   example one for larger sandboxes.
3. **Check** says *Ready*, or what is still missing.

**Defaults**, under **More settings**: sandboxes `2x8` and `4x16`, tier 9 for jobs that have waited 3 minutes,
5 runners, and only the included minutes of the plan as the budget.

**Fields of a pool on Depot** (the others are those of every pool, [below](#-fields))

| Field | Default | Meaning |
|---|---|---|
| Organisation on Depot | the first one connected | Whose plan pays for the sandboxes. |
| Plan | Developer | Developer (2,000 sandbox minutes a month), Startup (20,000) or Business (by contract). |
| Sandbox size for standard and large jobs | `2x8`, `4x16` | CPUs x GB of memory: an even number of 2 to 64 CPUs with 4 GB or more, up to 4 GB for each CPU. With `-arm` at the end, like `4x16-arm`, a sandbox on ARM: only with a runner image of your own for ARM, as the one CI-Plane uses is for x86_64. |

**What to know**

- **Sandboxes, not Depot's runners of GitHub Actions.** Depot sells both, with separate included minutes. Its
  [runners](https://depot.dev/docs/github-actions/overview) (`runs-on: depot-ubuntu-24.04`) work in organisations
  only, and could be a pool of the relay workflow ([Future work](future.md#-other-providers-of-github-actions-runners)).
- **Minutes.** Depot counts sandbox minutes at 2 CPUs, by the second, from the start of the sandbox to its end: a
  minute of `4x16` uses two. Depot CI and all other sandboxes of the organisation use the same minutes.
- **Price.** Beyond the plan, Depot bills $0.00005 per CPU and second: $0.006 a minute for 2 CPUs, $0.012 for 4.
  Credits you have on Depot pay for it. [Budget](#-budget) says how to allow that.
- **Time.** A sandbox lives up to 24 hours, so *A job may run at most* in the settings is the limit of a job.
  Until its runner is about to start, it lives 15 minutes at most, so that one CI-Plane lost sight of does not cost
  a day.
- **A sandbox never outlives its runner for long.** CI-Plane ends it when the job is over. While CI-Plane is away, it
  ends by itself: after the runner has exited, and when no job came within 20 minutes. Depot's API calls such a
  sandbox failed, whatever the runner did; CI-Plane reads in its logs how the runner ended.
- **Not in the job:** the sandbox joins neither the tailnet of the organisation nor gets its token for Depot Cache,
  as a job finds neither on a worker.
- **Security.** The runner's configuration is given to the script in the sandbox as a variable, which neither the job
  nor the logs of the sandbox show. Depot keeps those logs (what the script and the runner say, not the job's log). The
  API token is kept encrypted and sent to Depot's API only.

## 🪜 Tiers

A pool has a tier from 1 to 9, like a worker ([Workers](workers.md#-tiers)). The lowest tier with room wins.
Inside a tier, workers and pools take turns: the next job goes to the one with room whose last job is the longest ago,
so the jobs spread evenly, whatever the order on the page. A pool in tier 1 is used before the workers in tier 2, and
a pool in tier 9 only when nothing in the lower tiers has room. To fill your own workers before a pool, give the pool
a higher tier than theirs.

A pool has room when it is switched on, the tunnel is connected (on Depot it need not be), it has a machine for the job's size, fewer runners
than *Runners at the same time* are on it, its budget is not used up, it is not [pausing](#-when-a-pool-fails), and
the job has waited as long as *Use* asks. So for an even share of a tier, its pools are used *at once*: one for jobs
that have waited a while only joins in for those.

**Overflow.** Your workers in tiers 1 and 2; GitHub-hosted runners in tier 9, used only for jobs that have waited
3 minutes. A short burst waits for your workers; a long queue spills over.

| Pool | Tier | Use | Runners at the same time | Budget |
|---|---|---|---|---|
| GitHub | 9 | for jobs that have waited 3 minutes | 5 | no limit |

**Free minutes first.** A GitHub pool in tier 1, used at once, with the budget *only the included minutes*, takes
jobs before any worker until GitHub starts to bill the account for Actions minutes; then the workers take over until
the first day of the next month.

| Pool | Tier | Use | Runners at the same time | Budget |
|---|---|---|---|---|
| GitHub | 1 | at once | 5 | only the included minutes |

A job whose last start failed on a pool tries anything else first, as on a worker.

## 📝 Fields

| Field | Default | Range | Meaning |
|---|---|---|---|
| Name | the provider's | up to 40 characters | Unique among pools and workers. |
| Provider | GitHub-hosted runners | GitHub-hosted runners, CircleCI, Depot; Blacksmith and another provider for pools of earlier versions | Who runs the machines; fixed once the pool is added. CircleCI and Depot have fields of their own ([CircleCI](#-circleci), [Depot](#-depot)). |
| Repository | | a private repository CI-Plane sees | The relay repository with `.github/workflows/ci-plane-relay.yml`. Its owner pays the minutes. |
| Tier | 9 | 1 to 9 | 1 is used first; the workers and pools of a tier take turns. |
| Use | for jobs that have waited 3 minutes | at once, or 0 minutes to 24 hours | Only jobs that have waited this long for room go to the pool. |
| Runners at the same time | 5 | 1 to 100 | Your plan or provider may have its own limit of parallel jobs. |
| Machine for standard jobs | see [Providers](#-providers) | a `runs-on` label | |
| Machine for large jobs | see [Providers](#-providers) | a `runs-on` label, or empty | Empty: large jobs do not go to this pool. |
| Budget | the first that fits ([below](#-budget)) | no limit, runner minutes (1 to 10,000,000), US dollars (1 to 1,000,000), only the included minutes, the budgets set on GitHub, credits (1 to 100,000,000) | Per calendar month. The budgets on GitHub are for GitHub-hosted runners only, dollars and included minutes for those and for Depot, credits for pools on CircleCI. See [below](#-budget). |
| Enterprise | empty | the short name of an enterprise | Only for *the budgets set on GitHub*, when the organisation belongs to an enterprise. See [below](#-budget). |
| Token to read the billing | | a token of a person | For a relay repository of a personal account, and for the budgets of an enterprise. See [below](#-reading-githubs-billing). |
| On | on | | Off: the pool takes no new jobs; its runners finish. |

A pool with runners on it cannot be removed: switch it off, wait until they are done, then remove it.

## 🧮 Budget

The budget limits what a pool uses per calendar month, in UTC. When it is used up, the pool takes no new jobs until
the first day of the next month or until the budget allows it again; runners already on it finish. The event *… has
used …* or *… has cost …* appears on the overview, and a waiting job's reason says why the pool is left out. There
are five kinds, and **No limit**, with which the pool never stops because of its usage and the provider bills whatever
its plan does not include:

| Budget | The pool stops when | For |
|---|---|---|
| **Runner minutes** | its runners have used this many minutes this month | every provider |
| **US dollars** | GitHub bills this much for the Actions minutes of its relay repository this month, priced per machine; on Depot, the sandboxes of the organisation have cost this much beyond its plan | GitHub-hosted runners, Depot |
| **Only the included minutes** | GitHub bills the owner anything for Actions minutes this month, in any repository; on Depot, the sandbox minutes of the plan are used up | GitHub-hosted runners, Depot |
| **The budgets set on GitHub** | a budget on GitHub that stops usage and covers the relay repository's Actions minutes is used up | GitHub-hosted runners of organisations |
| **Credits** | the pipelines of its project have used this many credits of CircleCI this month | CircleCI |

**Runner minutes** are what CI-Plane counts itself: from the moment a runner is online until it is gone, every
started minute, per runner. A runner that never came online counts nothing. For a pool of GitHub-hosted runners whose
billing CI-Plane can read, GitHub's count of the relay repository counts when it is higher: it also has the half
minute a machine needs to start the runner. Every minute counts the same, whatever the machine: for a pool with a
[larger runner](https://docs.github.com/en/actions/reference/runners/github-hosted-runners), dollars are the better
measure.

**Credits** are what CircleCI counts for the runs of CI-Plane's workflow in the pool's project, as its Insights
show them a few minutes after a run has ended. CI-Plane reads them every 15 minutes, and adds what its runners have run
since, at the credits a minute CircleCI charged so far (20 a minute before it has charged any): the pool rather stops a
little early than late. CircleCI shows no plan and no credits left through its API, so the budget is the number you
enter: **30,000 a month** on CircleCI's Free plan, where CircleCI blocks the jobs once they are used up and bills
nothing. Other projects of the same organisation on CircleCI use the same credits without CI-Plane seeing them: give
the pool a budget that leaves room for them. The month is the calendar month in UTC; CircleCI may renew the credits
of a plan on another day.

**On Depot**, CI-Plane reads every 15 minutes how many sandbox minutes the whole organisation has used in Depot's
current billing period, which may begin on another day than the first, and compares them with those of the plan you
chose. It adds what its own runners used since: runners that ended at the larger of the pool's sandboxes, so the pool
rather stops a little early than late. *Only the included minutes* stops there. *US dollars* goes on beyond them,
until the minutes above the plan cost this much at Depot's list price: the way to use credits you have on Depot. The
fee of the plan itself is not in it, and Depot tells CI-Plane neither your credits nor a price of your own. Two pools
of the same organisation see the same minutes, so the lower budget of the two stops its pool first. On the Business
plan, whose minutes and prices CI-Plane does not know, only runner minutes or no limit work. On the other plans, the
pool shows its cost beyond the plan and the included minutes with every budget, also without a limit.

**US dollars** are, for GitHub-hosted runners, what GitHub bills after the included minutes, as its usage report says, per machine at its own
price. GitHub shows its numbers a few hours late, so CI-Plane adds the minutes it counted that GitHub does not show yet,
at the average list price of the latest reading that had minutes, this month's or an earlier one: the pool rather
stops a little early than late. Before GitHub has shown any minute of the relay repository, CI-Plane knows no price,
and the first hours of a new pool are not limited.

**Only the included minutes** uses the minutes of the owner's plan and nothing else: the pool stops when they are
used up ([below](#-the-included-minutes)), and in any case once GitHub bills the first cent. Where the
plan covers [larger runners](https://docs.github.com/en/billing/reference/actions-runner-pricing) (GitHub Team and
Enterprise Cloud), they use up the included minutes by their price: one minute with 4 CPUs counts as two. Where it does
not, GitHub bills them, and the pool stops at its first large job.

**The budgets set on GitHub** follows the budgets of the organisation (*Settings → Billing and licensing → Budgets and
alerts*): those of the organisation, its enterprise and the relay repository that stop usage when used up, for all of
Actions or for a machine (SKU) the relay repository used this month. Budgets that only alert are shown, not followed;
those of cost centres are left out, as CI-Plane cannot see what they cover. Without this, GitHub would stop the runs
itself, and the pool would [pause](#-when-a-pool-fails) after failed starts, longer each time.

An organisation that belongs to an enterprise has no budgets of its own: the enterprise keeps them, and GitHub does
not hand them to the app of the organisation. The pool then says so and takes no jobs. Enter the **enterprise** in the
pool, its short name as in `github.com/enterprises/NAME`, and a token that reads its budgets
([below](#-reading-githubs-billing)). The pool then follows the budgets of the enterprise, of the organisation, of the
relay repository, and of the cost centres the organisation or the repository is in.

A budget of $0 that stops usage (GitHub's default for paid usage) lets nothing be billed: GitHub stops the runs once
the minutes of the plan are used up. The **included minutes are then the limit** of the pool
([below](#-the-included-minutes)): it shows *… of 50,000* and stops there, before GitHub does. A budget above $0 is used
up when GitHub has billed that much.

### 🎁 The included minutes

GitHub's API does not say how many minutes a plan includes or how many are left, so CI-Plane works them out:

- **How many**: by the plan of the relay repository's owner, as GitHub publishes them: 2,000 a month for *Free*, 3,000
  for *Pro* and *Team*, 50,000 for *Enterprise*. For a plan CI-Plane does not know, or a contract with other numbers,
  the pool shows no such limit and stops when GitHub bills the first cent or a budget is used up.
- **How many are used**: the minutes of all **private** repositories that GitHub did not bill, Windows minutes
  twice, macOS minutes ten times and those of larger runners by their price. Public repositories run free of charge and use none; a repository the app
  cannot see counts as private. With an enterprise entered in the pool these are the repositories of the whole
  enterprise, whose organisations share the minutes; without, those of the owner.
- The minutes of the pool that GitHub does not show yet are added, as CI-Plane counted them.

So the limit is that of the account, not of the pool alone: a job on a GitHub-hosted runner in another private
repository uses the same minutes. The pool's sheet shows both, *Included minutes of the plan* and the *Runner minutes
of this pool*.

The pool shows this month's minutes, the cost, the budgets on GitHub, and GitHub's minutes and price per machine.

GitHub bills by repository. A pool whose budget rests on the billing needs a relay repository of its own; two pools
that share one count their minutes themselves.

### 🔎 Reading GitHub's billing

For pools of GitHub-hosted runners, CI-Plane reads GitHub's usage report of the relay repository's owner every 15
minutes, at once for a pool that is new or changed and when a month begins, and every 5 minutes while that fails for
a budget that rests on it. It only reads; nothing changes on GitHub.

- **Organisation**: the app of the [account for runners](#-accounts-for-runners) reads it. GitHub asks for the
  organisation permission *Administration: Read-only*. Apps CI-Plane creates for organisations ask for it; to add it
  to an earlier one, open the app on GitHub (*the organisation's Settings → Developer settings → GitHub Apps → Edit →
  Permissions & events*), set **Administration** under *Organization permissions* to *Read-only*, save, and accept
  the new permission on the installation's page. The pool's message links there.
- **Personal account**: GitHub lets no app read it. Create a
  [fine-grained token](https://github.com/settings/personal-access-tokens/new) of the account with the account
  permission **Plan: Read-only** and nothing else, and enter it in the pool. CI-Plane keeps it encrypted; it is never
  shown again. When it expires, the pool says so; enter a new one. GitHub has no budgets of personal accounts to read.

- **The plan and the repositories**: the app reads the owner's profile for its plan, and each repository in the usage
  report for whether it is public. No further permission is needed.
- **Budgets of an enterprise**: GitHub shows them to a person only. Create a
  [classic token](https://github.com/settings/tokens/new?scopes=manage_billing:enterprise) of an owner or billing
  manager of the enterprise with the scope **manage_billing:enterprise** and nothing else, and enter it in the pool
  with the enterprise's name; the same token reads the usage of the whole enterprise for the included minutes. If the
  organisation asks for single sign-on, authorise the token for it. An owner of
  the organisation who is neither sees only the budgets of the organisation and its repositories, not the enterprise's
  own. The usage is still read by the app.

A budget of minutes works without the billing: the pool then counts by itself. The other kinds rest on it, so the
pool takes no jobs while CI-Plane has no reading of this month, or the last one is older than three hours (an outage of
GitHub passes; a permission that was taken away does not). **Check** and the pool's sheet say why.

## ⏸️ When a pool fails

A pool that fails pauses and comes back by itself. A failed start counts against the pool when its workflow did not
run, or its runner did not come online in time. After each failed start in a row, the pool pauses longer:

| Failed starts in a row | 1 | 2 | 3 | 4 | 5 | 6 | 7 and more |
|---|---|---|---|---|---|---|---|
| Pause | 1 minute | 5 minutes | 15 minutes | 1 hour | 3 hours | 6 hours | 12 hours |

Then it is tried again. Meanwhile its jobs go to the other workers and pools, or wait; nothing is lost. Most failures
are a hiccup of the provider that is over within minutes, so the first pauses are short. A pool that is broken for
hours (workflow removed, minutes used up) costs two failed tries a day at most, and still notices the fix by itself.

- A runner that comes online on the pool ends the pause and resets the count.
- After a pause one runner tries the pool; the other jobs go elsewhere until it is online, so they do not fail with it.
- A job whose start failed on a pool, for whatever reason, takes a worker that has room before it tries that pool again.
- **Try again now**, or any change to the pool, ends the pause at once.
- Failures that say nothing about the pool do not count: GitHub's rate limit, a network error, an outage of GitHub,
  a tunnel that is down. Runners that were already starting when the pool paused count as the same failure.

The pool shows why it pauses and until when, and a waiting job's reason says so: *… pauses until 14:05 UTC after
2 failed starts in a row*. The usual causes:

- The workflow is missing, disabled, or not on the default branch.
- The GitHub App may not start workflows (*Actions: read* only).
- The minutes or the spending limit of the account are used up, or the provider has no machine with that label. A
  [budget](#-budget) in dollars, of the included minutes, or that follows the budgets on GitHub stops the pool before.
- GitHub cannot reach CI-Plane's address, so runs cannot collect their runner.

## 🧱 The same environment everywhere

On a pool's machine, the relay workflow (or the pipeline on CircleCI, or CI-Plane itself in a sandbox on Depot) starts the same two containers as on a worker, with the same start script:
the job's own Docker daemon (`docker:dind`) and the runner image from the settings
([How it works](how-it-works.md#-on-the-worker)). A job finds the same tools, the same paths and its own Docker
wherever it runs. Left out there is what only makes sense on a server that is shared and kept:

| | On a worker | On a pool's machine |
|---|---|---|
| Registry mirror | yes | no: Docker Hub is used directly |
| Memory of the size and the slice of all runners | yes | no: the machine is the job's alone |
| CPU priority | the worker's | no |
| Images | pulled in advance | pulled for each runner, about 15 to 25 seconds |

The size decides which machine a job gets: *Machine for standard jobs* or *Machine for large jobs*. Its CPUs and
memory in the settings do not apply; the machine has what the provider gives it. A private runner image that needs a
login cannot be pulled there.

## 💸 What it costs

Each runner is a run of the relay workflow, billed to the relay repository's owner by the provider, from the moment
the machine starts until the runner exits after its job: about a minute more than the job, plus the pull of the
images. The relay repository is private, so GitHub bills the minutes even for jobs of public repositories. Nothing is
used while the pool takes no jobs. Larger runners and other providers cost more per minute; their price lists say how
much.

A standard GitHub-hosted machine of a private repository has fewer CPUs than the default standard size (4 CPUs).

## 🧷 What can go wrong

| | What CI-Plane does |
|---|---|
| The runner is not online within ten minutes (no machine free, parallel job limit) | The runner is given up, the job goes back to the queue, and the pool pauses ([above](#-when-a-pool-fails)). |
| The run ends before its runner took the job | Like a runner that exits on a worker: the job goes back to the queue with growing waits. |
| The run is cancelled or the machine dies while the job runs | Like a lost worker: once GitHub fails the job, CI-Plane has GitHub run it again ([Reliability](reliability.md#-a-job-whose-worker-is-lost)). |
| The job runs into the six hours a run of the relay workflow may take, the hours of the plan on CircleCI, or the 24 hours of a sandbox on Depot | CI-Plane ends the runner ten minutes earlier, as a job that ran too long. It is not run again. *A job may run at most* applies as well, if it is shorter. |
| The job is taken by another runner meanwhile | The runner on the pool is not needed: its registration is removed and its run is stopped. |
| CI-Plane restarts while runs start | The configurations waiting to be collected are stored encrypted, so the runs still get them. |
| CI-Plane is down while runners wait on a pool | Each stops by itself after 20 minutes without a job. A job that is running finishes. |
| Someone starts the relay workflow by hand, or re-runs a run | The run gets nothing: only runs the app of the pool's account started may collect a runner, and only once. |
| Someone changes `ci-plane-relay.yml` | Its runs get nothing unless they still call the relay runner workflow at `relay-v2`, which they cannot change. A token made for another address, to be passed on to CI-Plane, is refused. |

## 🔒 Security

- **Who collects a runner.** The run shows an OIDC token of GitHub Actions. CI-Plane checks its signature against
  GitHub's published keys, the issuer and expiry, and that:
  - its audience is CI-Plane's own address, so a token made for anywhere else is no good here, and this one is no
    good anywhere else;
  - it comes from the relay repository, matched by its id, not only its name;
  - the workflow is `ci-plane-relay.yml` on the default branch, so a pull request cannot change what runs;
  - the run was started by the app of the pool's account (`workflow_dispatch`), the one that dispatched this runner;
  - the job is CI-Plane's relay runner workflow at the tag `relay-v2` (`job_workflow_ref`), so nobody with access to
    the relay repository can change the steps that run the runner;
  - the run's title names a runner that waits for this repository, and the run is not older than it;
  - the job runs on the machine the runner was started for, by its `runs-on` label, and for a pool of GitHub-hosted
    runners on a machine of GitHub's own. The machine is an input of the run, so a changed calling file could name
    another one; such a run gets nothing.
- **One run, one attempt.** Each configuration goes to one run only; a re-run gets nothing.
- **What the run gets**: the runner's configuration and the start script, both from CI-Plane. The configuration never
  goes to GitHub as an input, so it does not show in the run; the start script reads it from its input, not its
  command line.
- **What the job sees.** The script and the containers run without the variables and tokens of the relay workflow,
  which has only `id-token: write`. The job runs in the runner container, as on a worker.
- The relay repository is private, because its runs show the names of your runners. They never show a configuration.

**On CircleCI** the job shows CircleCI's OIDC token at `https://<your address>/webhook/circleci`, made with CI-Plane's
address as its audience (`circleci run oidc get`). CI-Plane checks its signature against the keys CircleCI publishes
for the organisation of the pool's project (found through its OIDC discovery document, on CircleCI's own host), the
issuer of that organisation, the audience and the expiry, and that:

- it names the pool's project, by CircleCI's id;
- it names the pipeline CI-Plane triggered for a runner that waits, by the id CircleCI gave the pipeline when it was
  triggered: a pipeline started by anyone else, or by a push, gets nothing;
- the job is not a rerun with SSH, into which a person could log in;
- CircleCI reports the pipeline's config to be CI-Plane's, unchanged, with no setup workflow before it: whoever may
  push to the project's repository cannot change the steps that run the runner;
- the project has no environment variables, and the job runs with no context: CircleCI hands those to every job,
  where variables like `SHELLOPTS` or `PATH` could change what its shell does, whatever its config says;
- only one job collects the runner: a rerun of the workflow is another job and gets nothing.

The configuration never goes to CircleCI as a parameter; the pipeline's parameters show the runner's name, CI-Plane's
address and the resource class only. The API token of the pool is kept encrypted and sent to CircleCI's API only.
