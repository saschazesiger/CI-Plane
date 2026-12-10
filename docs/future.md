# 🔭 Future work

This page lists ideas that were considered and **not built**, with what each would need, so they can be picked up
later. Nothing here works today unless it says so.

| Mark | Meaning |
|---|---|
| ✅ built in | a preset of CI-Plane; its tests cover it against a simulated GitHub, not on the provider's machines |
| 🧪 untested | should work as it is, but nobody has tried it |
| 📝 not built | needs code |

## 🧩 Other CI services as pools

[Pools](pools.md) start a runner of GitHub Actions through a workflow on a machine of GitHub Actions. A CI service
that is not a provider of GitHub Actions runners needs a [provider](providers.md) of its own: another way to start the
machine, and another way for the machine to prove who it is when it collects the runner, unless CI-Plane starts the
runner on it itself. CircleCI and Depot have one.

### CircleCI ✅

Built in: see [Pools on CircleCI](pools.md#-circleci). Its tests cover it against a simulated CircleCI; a test run
by hand (`internal/circleci/live_test.go`) runs a GitHub Actions job on a machine of a real CircleCI project.

### Depot ✅

Built in, in Depot's sandboxes: see [Pools on Depot](pools.md#-depot). Its tests cover it against a simulated Depot; a
test run by hand (`internal/depot/live_test.go`) runs a GitHub Actions job in a real sandbox.

### Travis CI 📝 (not recommended)

The same idea through API v3 (`POST /repo/{slug}/requests` with a custom config). Against it:

- No confirmed OIDC support: collecting the runner would need a stored secret in Travis instead of a token that
  proves which build asks.
- No lasting free plan.
- Reports that builds started through the API with a custom config are unreliable.

## 🏊 Other providers of GitHub Actions runners

🧪 Providers whose machines run GitHub Actions jobs by a `runs-on` label should work through the relay workflow:
Depot's runners of GitHub Actions (its sandboxes are [built in](pools.md#-depot)), Namespace, Ubicloud, WarpBuild,
BuildJet. They are **untested**. What to check for each:

- its GitHub App is installed on the relay repository (most need an organisation), whose account is connected as an
  account for runners;
- the label of a machine for standard and for large jobs;
- the machine has Docker, `curl` and `jq`, and may run privileged containers (the job's own Docker daemon);
- the OIDC token of the run is GitHub's, as on GitHub-hosted machines.

Once one is tried, it needs only a description with its default labels, as Blacksmith has
([Providers](providers.md#-add-one)).

| Provider | Status |
|---|---|
| GitHub-hosted runners, Blacksmith | ✅ built in; see [Pools](pools.md#-providers) |
| Depot's runners (`depot-ubuntu-24.04`), Namespace, Ubicloud, WarpBuild, BuildJet | 🧪 untested |

## 💡 Other ideas 📝

- **Real minutes of other providers.** Pools of GitHub-hosted runners follow GitHub's billing, pools on CircleCI its
  credits, pools on Depot its sandbox minutes ([Budget](pools.md#-budget)); those of Blacksmith and others are counted by CI-Plane, as their providers
  would need their own API.
- **A registry login per pool.** A private runner image that needs a login cannot be pulled on a pool's machine
  today. A login stored encrypted per pool, handed to the run with the configuration, would allow it.
- **Cloud VMs as workers.** Start a VM at a cloud provider when the queue grows, add it as a worker, remove it when
  it has been idle for a while. Needs a cloud API token, an image with Docker, and the setup command run at boot.
