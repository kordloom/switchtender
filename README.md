<p align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="assets/logo-train-tracks-dark.png">
    <img src="assets/logo-train-tracks.png" alt="SwitchTender" width="240">
  </picture>
</p>

<h1 align="center">SwitchTender</h1>

<p align="center">
  <a href="https://switchtender.com"><img
    src="https://img.shields.io/badge/website-switchtender.com-0969da"
    alt="Website"></a>
  <a href="https://demo.switchtender.com/ui/held?who=agent"><img
    src="https://img.shields.io/badge/live%20demo-demo.switchtender.com-1f883d"
    alt="Live demo"></a>
  <a href="https://github.com/kordloom/switchtender/actions/workflows/ci.yml"><img
    src="https://github.com/kordloom/switchtender/actions/workflows/ci.yml/badge.svg?branch=main"
    alt="CI status"></a>
  <a href="https://github.com/kordloom/switchtender/actions/workflows/supertest.yml"><img
    src="https://github.com/kordloom/switchtender/actions/workflows/supertest.yml/badge.svg?branch=main"
    alt="supertest"></a>
  <a href="https://github.com/kordloom/switchtender/releases"><img
    src="https://img.shields.io/github/v/release/kordloom/switchtender"
    alt="Latest release"></a>
  <img src="https://img.shields.io/github/go-mod/go-version/kordloom/switchtender"
    alt="Go version">
  <a href="LICENSE"><img
    src="https://img.shields.io/badge/license-BSL%201.1-blue"
    alt="License"></a>
</p>

**Approve exactly what runs. Prove it to anyone.** SwitchTender is a self-hosted server that runs
Ansible, Terraform, OpenTofu, Bash, PowerShell, Python, and Go, with pipelines, drift detection, and
a live host-by-task matrix. An approval binds the inventory, image, commit, and plan the approver
saw, and a run that no longer matches is refused. AI agents wait for a person by default and can
never approve. Every finished run leaves a signed receipt anyone can verify offline.

Free to self-host with no host or seat caps. One binary, one SQLite file, no Kubernetes.
Imports from AWX, AAP, Semaphore, Rundeck, and Jenkins, with a dry run first.
Source-available under BSL 1.1.

## Contents

- [The path every change walks](#the-path-every-change-walks)
- [AI agents as principals](#ai-agents-as-principals)
- [Proven against a real cluster on every push](#proven-against-a-real-cluster-on-every-push)
- [Why](#why)
- [Already on AWX?](#already-on-awx)
- [Free, with no caps](#free-with-no-caps)
- [If KordLoom stops](#if-kordloom-stops)
- [See it](#see-it)
- [Requirements](#requirements)
- [Quick start](#quick-start)
- [Documentation](#documentation)
- [Design](#design)
- [The name](#the-name)
- [Roadmap](#roadmap)
- [Status](#status)
- [History](#history)
- [License](#license)

## The path every change walks

    request -> identity -> policy -> risk -> approval -> execution -> evidence -> verification

Eight stages, one gate. A change made around the gate is not blocked, and
[the side door](docs/side-door.md) covers how it still turns up. Five of them are the ones a
change-control review asks about:

**1. Request.** Every change enters through one submission path: the API, the UI, a template launch,
a schedule, a webhook, a pull request comment, or an AI agent over MCP. The request is recorded on
the tamper-evident hash chain before anything acts on it, with who asked, how they authenticated,
and a commitment to exactly what was asked. A change that cannot be recorded is refused, not
performed silently.

**2. Policy.** A separable, fail-closed engine decides before execution: proceed, hold for a
person's sign-off, or refuse outright. Policies match on the tool, the command, the target
inventory, the assessed risk of the operation, and who is asking, so an agent's request can face
rules a person's request does not, and a run an agent asks for is held for a person even when no
rule is written. Policies live in the database or in a reviewed YAML file, and a gate that cannot be
evaluated refuses the run rather than waving it through. Terraform and OpenTofu get a second,
content-aware gate: the plan runs first, and an apply that would destroy more than the policy allows
is held with the plan attached.

**3. Approval.** A held run cannot be claimed by any executor until an approver releases it, in the
UI, over the API, or with a `/switchtender apply` comment on a GitHub or GitLab pull request,
written from the forge account the approver linked. The decision is itself a chain entry: it names
the approver and commits a digest of the exact spec being released, so an approval binds to content,
not to a run id whose meaning could drift. The executor recomputes that digest before running and
refuses a spec that changed after the decision.

**4. Execution.** Local workers, shared-database workers, or relay workers across a network
boundary, with opt-in container execution for every built-in tool. The same policies gate execution wherever the
run is claimed, fail closed, and the outcome, exit code, per-host results, a digest of the full log,
and the spec digest, is committed to the chain by the process that observed it finish.

**5. Evidence.** `switchtender receipt <run-id>` seals the whole story, the request, the decision,
the execution, the outcome, into one signed file. `switchtender verify` checks it with no database
and no network: every chain link recomputes, the approver's decision provably binds the digest of
the spec that executed, and, when anchoring is configured, external RFC 3161 timestamps fix the
history in time. Once the chain is anchored and the reader pins both the install's key and the
timestamp authority, the check needs no trust in the server that produced it. The same bytes verify
under the open [loomseal](https://loomseal.com) verifier, which KordLoom also publishes, and its
separate Python reference implementation, both held to the same conformance vectors.

The remaining three stages are load-bearing but not headline: identity resolves who is asking and
caps what an agent may ever do, risk grades each operation from its command and its reach so
policy can act on it, and independent verification is what turns the evidence from a claim the
operator makes into a statement a third party checks.

Precision about the offline claim, because it is the claim that matters: verification reads one
file and the key fingerprint you obtained out of band. Without the pinned fingerprint, verify
proves the receipt is internally intact but not who signed it. A range receipt discloses the run's
outcome, decisions, and redacted spec. A sparse receipt proves the run's own entries belong to the
chain and discloses nothing about neighboring tenants' entries, but it does not show the outcome or
the decisions, and it is the form a non-admin receives. A run that dies with the process that ran it
and never commits an outcome cannot be receipted, and the receipt command says so rather than
producing something weaker.

## AI agents as principals

An AI agent that changes infrastructure is a principal here, not an API key. Its token is minted as
an agent's, naming the human it acts for, and that classification is enforced and recorded, never
guessed from traffic:

    switchtender token new --agent --user admin --name prod-remediator

- **Bounded authority.** An agent token is capped below admin no matter what account it is bound
  to. It can launch and propose work, but it can never manage identity, access, or secrets, and it
  can never approve a run, including its own. That holds by construction. The person the agent acts
  for may approve its runs unless a Team rule requires a different approver.
- **Its own rules.** An agent's run waits for a person's approval on every tier with no policy
  written, its dry runs included, since a check or a plan still runs code with the server's
  credentials. An agent's Terraform or OpenTofu apply takes two approvals: one before anything
  plans, and one for the apply its plan proposes, carrying the saved plan. A rule with
  `effect: exempt` lifts that hold for an agent's launch of a saved template it covers, never for a
  run the agent composed itself, and one that names the agent's
  `actor` label must also name the `account` its token is bound to
  ([Agent runs are held by default](docs/policy.md#agent-runs-are-held-by-default)). Rules can do
  what the default hold does not: refuse what an agent may never ask for, so no person can release
  it either, and require that someone other than the person the agent acts for approve a change
  nobody can take back. An exemption lifts only the default hold, so a rule like these still
  applies to a run it covers. Refusing outright and grading rules by risk or reversibility are
  Pro. Scoping rules by actor or account and requiring a distinct approver are the full policy
  engine, which Team covers, so the rules below need Team:

      policies:
        - name: agents-never-drop-databases
          actor_kind: agent
          command_contains: "drop database"
          effect: deny
        - name: agent-irreversible-needs-another-person
          actor_kind: agent
          reversibility: irreversible
          require_distinct_approver: true

- **Attributed forever.** Every action lands in the chain as `actor_type: agent`, on behalf of the
  named human, committed by the entry hash, so a change an agent made cannot later be presented as
  a person's.
- **The same receipt.** The run an agent requested and a person approved produces the same signed,
  offline-verifiable receipt as any other change, showing the agent asked, the person approved
  exactly this spec, and this is what happened. A run a rule with `effect: exempt` let through
  names that rule instead.

The MCP server (`switchtender mcp`) is how an agent talks to the gate: it can list templates,
propose runs, and read results, it deliberately has no approve tool and no credential access, and
it starts only for an agent token. The full walkthrough is in
[Run an AI agent through the gate](docs/agents.md).

## Proven against a real cluster on every push

Every push to main deploys this repository's own Helm chart into a fresh Kind cluster and proves the
Community build against three real SSH machines: a playbook runs across the fleet, the marker it
wrote on each machine is read back over `kubectl exec`, and the receipt is verified offline by a
binary that never spoke to the cluster. The governed arc, from a destructive playbook graded
irreversible by its own text, through a hold an AI agent cannot release on its own request, to a
real deletion verified over `kubectl exec`, runs in the paid build's own pipeline on each release
tag. In that pipeline, rewriting one recorded name makes verification refuse. Every claim and its
evidence lands in the run's summary, with screenshots of the deployed UI in the artifacts.

[How to read a run, and what it has already caught](docs/supertest.md). Run it yourself:

    go run ./test/supertest -skip-team

Two smaller proofs travel with the repository. `scripts/prove.sh` walks the whole claim in about a
minute against a server it starts itself, with a real token for the agent and another for the
person, and with no approval policy written: the agent proposes a destructive change, the built-in
hold on agent runs holds it, the agent is refused when it tries to approve itself, a person approves
the exact content, the deletion really happens, and the signed record verifies against the server's
published key, then fails verification once the script rewrites who asked. And before you migrate
anything:

    switchtender assess awx export.json

reads your existing estate and reports what comes across, what does not, and which of your
templates nobody currently has to approve, without writing a thing.

## Why

AWX asks for a cluster before it runs a playbook. A Kubernetes operator,
Postgres, Redis, and a mesh to reach your hosts, all standing before the first task does. Then a run
finishes as a streamed log with a host status bar, and across runs nothing flags a flaky host or
trends a task's duration.

SwitchTender runs those same playbooks from one binary and treats every run as structured data you
can read, split, and remember. One process, one database, and a live host-by-task matrix instead
of scrollback.

|                                      | SwitchTender                                                                        | AWX                                             | Semaphore                |
|--------------------------------------|-----------------------------------------------------------------------------------|-------------------------------------------------|--------------------------|
| Deploy                               | One binary and one SQLite file, running in seconds.                               | A Kubernetes operator, Postgres, Redis, and Receptor first. | One binary.              |
| Every&nbsp;run                       | A live host-by-task matrix you read like a dashboard, with per-task drill-down.   | A host status bar over a streamed log, with per-event host drill-down. | A streamed log with per-host OK and failed counts for Ansible. |
| Big&nbsp;jobs                        | Sharded across hosts, balanced by their measured duration, only failed shards retried. | Sliced round-robin, with no balancing.     | No splitting at all.     |
| Memory&nbsp;across&nbsp;runs         | Flaky hosts flagged, durations trended, every host's history kept.               | Job history and per-host summaries, no flaky-host flag or trend. | Each task's log, no host tracked across runs. |
| Pipelines                            | A dependency graph with a drag-and-drop editor, passing Ansible `set_stats` outputs from one step to the next. | A visual workflow builder.       | A workflow graph with approval nodes and a visual editor, listed as Pro in its docs. |
| Leaving&nbsp;your&nbsp;old&nbsp;tool | Importers read AWX, Semaphore, Chef, Puppet, Rundeck, Jenkins, and crontabs. AWX and Semaphore bring projects, inventories, credential shells, templates, surveys, and schedules; Rundeck and Jenkins bring templates, surveys, and schedules, against an inventory you name, and a Rundeck project archive brings one project as well when its source control configuration names a repository this can reach; a crontab brings schedules; Chef and Puppet are desired-state systems rather than control planes, so they bring the fleet as an inventory, grouped by environment and, for Chef, by run-list role. [What each source brings over](docs/migration.md#what-each-source-brings-over). | Not applicable.                     | Not applicable.          |

The full head-to-head, including where SwitchTender is behind, is in the
[comparison](docs/comparison.md).

Checked against vendor documentation on 2026-11-11, for AWX 24.6.1 and Semaphore 2.20.23. These
products ship, and a table like this decays. If a row is out of date, open an issue and it gets
corrected.

SwitchTender sits above or alongside whatever already runs your changes. It does not ask you to rip
out Terraform, Jenkins, or GitHub Actions. It governs the changes that flow through it, and the
AWX import is the on-ramp.

## Already on AWX?

Run `switchtender assess awx export.json` on an AWX export to see what moves, what does not, and how
many of your templates run today with nobody required to approve them. The same report is on
[switchtender.com/assess](https://switchtender.com/assess), read in your browser and never uploaded.
`switchtender import awx export.json` then previews the import, and the same command with `--apply`
brings the projects, inventories, credential shells, templates, and schedules across. The
[migration guide](docs/migration.md) says what an import moves and what takes a person.

## Free, with no caps

Community has no host or seat caps, and the signed receipts and offline verification stay free. What
Pro, Team, and Enterprise add, and what they cost, is under [License](#license) and on
[switchtender.com/pricing](https://switchtender.com/pricing).

## If KordLoom stops

An install keeps running as it is. There is no license server and no phone-home, a paid license keeps
verifying offline through its term, and your data and receipts stay yours. Each release of the public core converts to
Apache 2.0 two years after it ships. [Continuity](docs/continuity.md) is the whole answer in one
place.

## See it

Poke at the [live demo](https://demo.switchtender.com/ui/held?who=agent), read-only and seeded with real runs against a made-up fleet, nothing to install.

A two-shard split executing live: the merged host matrix fills in as hosts report, one shard
fails on the broken database host while the other lands clean, and the timeline draws itself:

<img src="assets/demo-run.gif" alt="A split run executing live in the host matrix" width="100%">

Fleet health after a few runs: failure counts, flaky-host detection, and outcome sparklines per
host, remembered across every run:

<img src="site/assets/screenshot-fleet.png" alt="Fleet health with flaky detection and sparklines" width="100%">

## Requirements

- The tools your runs use, on the PATH of the server or worker: `ansible-playbook` and
  `ansible-inventory` for Ansible, unless `switchtender ansible install` has put a pinned
  ansible-core in the data directory ([Ansible runtime](docs/ansible-runtime.md)), and `terraform`,
  `tofu`, `python3`, `pwsh`, or `go` for the rest.
  Bash runs use the system shell. The container image already carries Ansible, Python, Terraform,
  and OpenTofu.
- Go 1.26 to build from source, or Docker Compose and the Helm chart to deploy.
- Nothing else for the default SQLite setup. PostgreSQL is optional, for running more than one
  instance.

## Quick start

Try the [live demo](https://demo.switchtender.com/ui/held?who=agent) without installing anything, or run it yourself.

One line with a Go toolchain installed:

    go install github.com/kordloom/switchtender@latest

The module floor is Go 1.26.12, which carries standard-library security fixes this product refuses
to build without. The default `GOTOOLCHAIN=auto` fetches it for you, and a toolchain pinned with
`GOTOOLCHAIN=local` needs 1.26.12 or newer installed.

Or grab a build for your platform from the [releases page](https://github.com/kordloom/switchtender/releases):
a `windows_amd64.zip` for Windows, a `tar.gz` of the binary for macOS and Linux, or a `deb`, `rpm`,
or `apk` package. Any of them runs as a desktop app: `switchtender desktop` starts a local server and
opens the UI in your default browser. Verify any download with `switchtender version --verify`, which checks the running
binary against the release's published hashes. [Verifying a release](SECURITY.md#verifying-a-release)
covers that, the cosign signature CI-built releases carry, installing the Linux packages, and the
container image, which is verified with cosign instead. Or build from source:

    go build -o switchtender .

Ansible runs need ansible-core, which the binary does not carry. If `ansible-playbook` is not on
your PATH, install a pinned, hash-checked one beside the database, from the directory you will serve
in. It needs a `python3` the release supports, 3.12 to 3.14 for the default, and takes a newer one
with a warning when it finds none. [Ansible runtime](docs/ansible-runtime.md) covers older Pythons
and offline installs:

    switchtender ansible install

Then serve:

    switchtender serve --addr :8080 --db switchtender.db

Bound to a network address like this, the first start on an empty database mints an admin token
and prints it once, or writes it to an `initial-admin-token` file when no terminal is attached, so
the API is authenticated from the first request. On loopback with no tokens it serves open, with a
warning. Export it, then submit a run:

    export ST_TOKEN=<the token serve printed>

    curl -X POST localhost:8080/v1/runs \
      -H "Authorization: Bearer $ST_TOKEN" \
      -d '{"tool": "bash", "command": "echo hello from switchtender"}'

That one needs nothing on disk. An Ansible run takes a playbook and an inventory instead, resolved
relative to the server's working directory unless the run names a project:

    curl -X POST localhost:8080/v1/runs \
      -H "Authorization: Bearer $ST_TOKEN" \
      -d '{"playbook": "site.yml", "inventory": "hosts.ini"}'

A run held for approval, by a rule or because an agent asked for it, must come from a project. One
that names its playbook by a path on the server is refused, since an approval cannot bind what a
file holds when the run is released.

Add `"shards": 4` to split it across four slices of the inventory.

Open http://localhost:8080 for the web UI and sign in with the same token.

Or run it as a local desktop app. On macOS open `SwitchTender.app`. Elsewhere one command picks a
stable loopback port, keeps its data in a per-user directory, and opens the UI for you:

    ./switchtender desktop

The desktop command binds loopback only and mints no token: it is the single-user shape, reachable
from that machine and nowhere else. The token above belongs to `serve`, which is the shape that
listens on a network.

Importing is a preview, then an apply. Point the import at an export to see what it would create,
then apply:

    ./switchtender import awx awx-export.json            # dry-run report
    ./switchtender import awx awx-export.json --apply     # create the objects

The same for `import semaphore`, `import cron`, `import rundeck`, which reads either a Rundeck job
export or a project archive, and `import jenkins`, which reads a Jenkins jobs directory or a zip of
one and turns freestyle jobs into templates.

Credentials come across as shells. Re-enter their secrets, since exports omit them by design. The
[switching-from-AWX guide](docs/switching-from-awx.md) walks the whole move, and the
[migration guide](docs/migration.md) covers every source.

Coming from [AWX](https://switchtender.com/awx-alternative),
[Ansible Automation Platform](https://switchtender.com/aap-alternative),
[Semaphore](https://switchtender.com/semaphore-alternative),
[Ascender](https://switchtender.com/ascender-alternative),
[Rundeck](https://switchtender.com/rundeck-alternative), or
[Jenkins](https://switchtender.com/jenkins-alternative).

To see it on your own machine, run the seeded read-only demo. It runs real playbooks, so it needs
Ansible on the host, or one `./switchtender ansible install` first, and it takes about two and a
half minutes to seed before it answers. It fills a fresh database with sample projects, templates,
and real runs, then serves it with every change blocked:

    ./switchtender demo --addr :8080         # or: docker compose --profile demo up --build, on :8081

## Documentation

The docs live in [docs/](docs/) and also render inside the app at `/ui/docs`.

| Guide | What |
|-------|------|
| [Quickstart](docs/quickstart.md) | Zero to a first run in a few minutes |
| [Upgrading](docs/upgrading.md) | What an existing install notices on upgrade, and what to do |
| [Switching from AWX](docs/switching-from-awx.md) | Import what you have, or set up from scratch |
| [Concepts](docs/concepts.md) | Runs, splits, pipelines, projects, templates, and the rest |
| [Configuration](docs/configuration.md) | Every command, flag, and environment variable |
| [Desktop](docs/desktop.md) | Run SwitchTender as a local desktop app |
| [Features](docs/features.md) | The full capability list |
| [AI agents](docs/agents.md) | Put an AI agent behind the approval gate and prove what it did |
| [Extend in Go](docs/sdk.md) | The SDK: add tools, AI providers, secret engines, and notifiers |
| [HTTP API](docs/api.md) | Every endpoint the server exposes |
| [Migration](docs/migration.md) | Moving off AWX, Semaphore, Rundeck, Jenkins, Chef, Puppet, or cron in detail |
| [Comparison](docs/comparison.md) | How SwitchTender compares to AWX, AAP, Semaphore, Ascender, and Rundeck |

Deploy with the `docker-compose.yml` at the root, which brings up a server on SQLite, or PostgreSQL
and a server, plus a worker on a Team
license, or with the Helm chart under [deploy/helm](deploy/helm).

## Design

A single-binary monolith on purpose. The serve command hosts the HTTP API, an in-process executor
with a bounded worker pool, the cron scheduler, and the embedded UI.

- Storage is SQLite through a pure Go driver in WAL mode. No cgo, one database file, and the store
  sits behind an interface a Postgres backend can satisfy for multi-instance deployments.
- Structured events come from an embedded Ansible callback plugin that writes one JSON object per
  event to a sidecar file. The dispatcher tails the sidecar as the run executes, storing and
  publishing events without touching the human-readable log.
- Every run executes under its own cancel context. Canceling a split parent stops all of its
  shards. Canceling a pipeline stops the current step and halts the sequence.

## The name

A switchtender keeps the line: watching every train, holding the lantern, making sure each one runs on
time, on the right track, and clear of the next. Good name for the job this tool does, since it
watches every host, proves every change, and stands guard over the whole fleet. A few internal
packages still carry rail-yard codenames, the roundhouse runs the playbooks and the dispatcher
coordinates them, but the API, the UI, and everything you operate speak plain Ansible. No glossary
required.

## Roadmap

What comes next, engines and near-term work alike, is in [docs/roadmap.md](docs/roadmap.md).

## Status

Version 1.x. Source-available under the Business Source License 1.1. The execution engine, the
control plane, and the importers for AWX, Semaphore, Rundeck, Jenkins, and cron are complete. The
HTTP API is served under a stable `/v1` base path. A change an existing install notices on upgrade
is listed in [Upgrading](docs/upgrading.md), with what to do about it.

## History

The commits before v1.101.0 each hold the code of an earlier release, v1.18.0 through v1.100.0,
tagged `snapshot/vX.Y.Z`. Those releases were published from an earlier repository that is no longer
public, and their release pages and downloads went with it. The binaries, packages, and checksum
manifests attached to v1.101.0 through v1.106.5 have been removed as well, so `switchtender version
--verify` on a build older than v1.107.0 cannot find its manifest. Upgrade to verify. Every release
from v1.101.0 on is built and signed from this repository, and from v1.107.0 on its signed files are
attached to the release.

## License

Business Source License 1.1. Read the source, run it, and use it in production. Community is free
and complete for leaving AWX: all seven engines, the importers, RBAC with organizations and teams,
the agent gate, which holds an agent token's runs for a person with no rule written, plain rules of
your own, require-approval policies and exemptions, approvals bound to the exact content released,
and the whole evidence engine with signed receipts and offline verification. Pro adds directory
sign-in (OIDC, SAML, LDAP, JWT), deny rules, and risk and reversibility floors at $500 a year for each
500 hosts. Team, from $7,500 a year by fleet band, adds the full policy engine, distributed
workers and named queues, and the relay that runs them inside networks the control node cannot
reach, the change register, and one-click drift reconcile. PostgreSQL, including active-active HA on
it, is Community. Enterprise, from $50,000 a year, adds the services that come from outside your
install: custody of your evidence, evidence work on your audit calendar, and the hosted witness,
which Team can also buy as an add-on. Every paid feature ships in the paid build, a separate
download unlocked by a signed license file: no license server, no phone-home, flat per org. The paid
code is kept in a private repository, mounted at internal/paid/impl as a git submodule that public
clones do not fetch. A Community build refuses each paid feature by naming the tier it needs, and
from v1.107.0 on the paid engine is not there to patch a key out of. The one reserved right is
offering SwitchTender to third parties as a hosted or managed service that provides its primary
functionality. Each version of the public core converts to Apache-2.0 two years after its release.

See `LICENSE` for the exact terms and [`LICENSING.md`](LICENSING.md) for what self-hosting grants,
how a commercial license works, and how to ask about support.

<p align="center">
  <img src="assets/switchtender-figure-banner.png" alt="A switchtender throwing the switch. See you down the line." width="100%">
</p>
