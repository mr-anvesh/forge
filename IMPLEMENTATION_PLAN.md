# Forge implementation plan

[Architecture](PROJECT.md) · [Build order](#1-build-order) · [Contracts](#3-contracts-to-implement-first) · [Work packages](#4-work-packages) · [Release checks](#5-release-checks)

**First milestone** — Change one job in a test repository to
`runs-on: forge-linux-arm64`. Watch it run in a previously idle Ubuntu VM on
the local Mac. The job must appear once in the usage ledger, the VM must
disappear, and a clean replacement must be ready for the next job.

Phase A provides the local foundation and simulated heartbeat. See the
[setup guide](README.md) for the verification commands. Live VM and GitHub
compatibility checks are pending. [PROJECT.md](PROJECT.md) defines the
product decisions. The contracts, migration names and test thresholds below
are proposed implementation details. Keep the trusted LAN model, two Linux
architecture labels, and one Go server. Production deployment is out of scope.

## 1. Build order

| Package | Depends on | Demonstrable result |
| --- | --- | --- |
| A · Foundation | — | Both languages validate the same messages. A local server starts with PostgreSQL. |
| B · Ubuntu and Multipass | A | A disposable native clone runs shell and Docker tests and disappears. |
| C · GitHub adapter | A | A test repository produces demand events and a known job record. |
| D · Agent and warm pool | B | The agent claims a guest exactly once and replenishes the pool within limits. |
| E · Reservations and baseline credits | A | Competing requests cannot double-book a slot or spend the same credits twice. |
| F · First real job | C, D, E | One repository, one node, one real Actions job, one settlement, one replacement. |
| G · Network scheduling and recovery | F | Multiple repositories and nodes share resources fairly and survive interruptions. |
| H · Calibration and dashboard | F for basic views, G for calibration | The operator can explain placements, costs, outages, and pool behavior. |
| I · Cross-platform rollout | G, H and each target host's B/D tests | Every advertised host and driver passes the same suite. |

**Build A first, then tackle B, C, and E independently.** B is the main
local feasibility test. Start on Apple Silicon and carry the same fixtures
to Linux x64 and Windows x64 as machines become available. A passing Mac
test qualifies only that host configuration. Keep real jobs on a test
installation until F succeeds. Complete G–I before general network use.

## 2. Architecture and ownership

```mermaid
flowchart LR
    GH[GitHub Actions]
    subgraph Server[Go server]
        Adapter[Scale set listeners and REST reconciliation]
        Alloc[DRF and device scoring]
        Tx[Lease and credit transactions]
        Hub[WebSocket gateway]
        Web[Server-rendered dashboard]
        Adapter -->|Demand| Alloc --> Tx
        Tx -->|Durable commands| Hub
        Hub -->|Guest ready| Adapter
        Adapter -->|Job outcome| Tx
    end
    DB[(PostgreSQL)]
    GH <-->|Long polling and JIT| Adapter
    Tx <--> DB
    Web <--> DB
    subgraph Host[Trusted machine]
        Agent[Rust supervisor and journal]
        MP[Local Multipass daemon]
        Pool[Ready Ubuntu VMs]
        VM[Single claimed VM]
        Agent --> MP --> Pool --> VM
        Agent -->|Bootstrap| VM
    end
    Agent <-->|Outbound WSS| Hub
    VM <-->|Workflow, checkout, logs and result| GH
```

| Owner | Decisions and state |
| --- | --- |
| GitHub | Workflow graph, cancellations, assignment to a registered runner, job times and conclusion. |
| Go server | Installation access, capacity allocation, repository fairness, exclusive leases, JIT issuance and credit balances. |
| Rust agent | Local resource ceilings, power policy, VM identity, pool inventory, deadlines and cleanup. It can decline any offer. |
| Ubuntu guest | Single-use runner, checkout, shell, job containers, services, Docker Engine and BuildKit. No host Docker dependency. |

Use one Go module and one Cargo workspace matching [the proposed monorepo](PROJECT.md#11-proposed-monorepo).
Keep calculations in pure functions with a supplied clock. Put external
effects behind narrow interfaces so simulated and real nodes exercise the
same scheduling code.

| Proposed module | Responsibilities |
| --- | --- |
| `server/internal/github` | Ensure scale set, update capacity, observe and acquire demand, issue JIT, look up job attempts and retire stale registrations. |
| `server/internal/scheduler` | Produce feasible candidates from a snapshot, rank them, reserve a slot and reconcile deficits. |
| `server/internal/devices` | Pair, authenticate, serialize commands per session, track acknowledgements and reconcile inventory. |
| `server/internal/store` | Transactions, migrations, leader locks, outbox, deduplication and indexed queries. |
| `server/internal/pricing` and `credits` | Compute immutable quotes, post holds and balanced transfers, release or correct a charge. |
| `server/internal/web` | Sign-in, setup, read models and audited controls that invoke the same application services as the agent API. |
| `cli/crates/forge` and `agent` | Parse commands, talk to the local supervisor, own the pool state machine and outbound connection. |
| `cli/crates/runtime` | Implement inventory, prepare, clone, check, start runner, stop and verify removal via one Multipass adapter. |
| `cli/crates/benchmark` and `images/ubuntu` | Version reference workloads, cloud-init, guest startup, tools and architecture-specific checksums. |

## 3. Contracts to implement first

### 3.1 Separate four identities

1. A **slot** is a stable numbered position on a device. Preparing and
   retiring VMs count against capacity. The stopped template uses disk
   but occupies no execution slot.
2. A **VM** has a generated name and a local journal entry before cloning.
   It may exist without a lease. Templates and unrelated VMs are excluded.
3. A **lease** binds one server reservation to a device slot, scale set,
   quote, and deadlines. One claimed VM per lease and one unique runner
   name per launch. A repeated offer returns the existing binding.
4. A **job attempt** is bound to a lease only after GitHub assigns the
   runner. Correlate by scale set, runner ID/name, repository and workflow
   run. Confirm run attempt and numeric job ID via GitHub before settlement.

Keep scale-set request IDs, the [scale-set job ID](https://github.com/actions/scaleset/blob/v0.5.0/types.go)
and the [REST job ID](https://docs.github.com/en/rest/actions/workflow-jobs)
in distinct fields. Never cast one to another or join by display name,
queue order, commit SHA, or the webhook that suggested demand. Reconcile
ambiguous events. Test matrix jobs and reruns explicitly.

### 3.2 Persistent records and invariants

Use opaque internal IDs, UTC timestamps, integer resource units, and
integer microcredits. Preserve large GitHub IDs losslessly in JSON.

| Migration under `server/migrations/` | Tables and constraints |
| --- | --- |
| 001 · Scope | Users, accounts, memberships, installations, repositories, budgets, scale sets. Unique active set per repository and architecture. |
| 002 · Devices | Devices, sessions, slots, template revisions, benchmark runs. Unique device and slot number pair, monotonic session epoch. Store credential hashes. |
| 003 · Coordination | Leader epochs, listener checkpoints, requests, leases, VM bindings and runner registrations. Partial unique index for one live lease per slot including cleanup and quarantine. Unique VM name per device and unique runner name. |
| 004 · Events | Webhook receipts keyed by delivery ID, outbox keyed by command ID, receipts, job attempts unique by repository, run, attempt and REST job ID. Store unmatched events for retry. |
| 005 · Accounting | Pricing versions, quotes, holds, settlements, ledger transactions, postings and audit events. One quote and hold per lease, one terminal resolution per hold and one settlement per job attempt. |

Use a small local SQLite journal for the agent, separate from the server's
PostgreSQL database. Persist VM role, name, template, slot, state, lease ID,
generation, hard deadline, command results and pending cleanup. Never store
JIT payloads. Use a local lock so two supervisors cannot control one pool.

### 3.3 Agent protocol

Define JSON schemas and accepted/rejected examples in `protocol/v1/`.
Use explicit units, a versioned envelope, bounded message sizes and command
IDs. Reject incompatible major versions before offering capacity.

| Direction | Messages | Required behavior |
| --- | --- | --- |
| Agent → server | `hello`, `inventory`, `heartbeat` | Report device, session epoch, architecture, template, driver, limits, power and slot states. Reconcile before accepting offers. |
| Server → agent | `offer`, `renew`, `drain`, `teardown` | Include command ID, leader epoch, session epoch, target and deadline. Lease commands also include slot, lease and generation. |
| Agent → server | `claimed`, `declined`, `guest_ready`, `runner_started`, `exited`, `removed` | Persist before acknowledging. Return the original result for duplicate commands. Include explicit failure reasons. |
| Server → agent | `launch` | Send one-use configuration on the authenticated connection for the current ready lease. Persist only the issuance decision. |

Proposed offer fixture with illustrative values

```json
{
  "v": 1, "type": "offer", "command_id": "cmd-019",
  "device_id": "node-04", "session_epoch": 12, "leader_epoch": 7,
  "slot": 1, "lease_id": "lease-241", "generation": 3,
  "arch": "arm64", "template": "ubuntu-24.04-arm64-r1",
  "vcpu": 2, "memory_mib": 4096, "disk_gib": 40,
  "offer_expires_at": "2026-12-15T10:01:30Z",
  "hard_deadline": "2026-12-15T10:31:30Z",
  "quote_id": "quote-241", "max_microcredits": 60000000
}
```

The leader epoch fences old allocators. The session epoch fences old
connections. The slot generation fences a previous occupant. Preserve active
leases through leadership changes after reconciliation. An old command
must never stop the next occupant. Use monotonic timers while awake and
recheck absolute deadlines on resume. Renewals cannot extend the original
hard deadline. Keep boot and cleanup time separate from billable runtime.

### 3.4 Durable commands and single-use credentials

Ordinary commands use an at-least-once transactional outbox with retries.
JIT delivery is the exception. Commit a unique launch intent and runner
name, recheck ownership, then request the JIT payload outside the database
transaction. Send it once in memory. Record the attempt even if the
acknowledgement never arrives. A duplicate intent triggers inspection.
On an ambiguous outcome, quarantine the slot, query GitHub and the agent,
retire stale registration, and destroy the claimed VM before replacement.
Do not automatically replay workflow steps.

## 4. Work packages

### A · Monorepo and local development

- [x] Create the directories in PROJECT.md section 11. Pin Go, Rust, and
  dependency versions. Write a README covering host setup, configuration
  precedence, and test commands.
- [x] Add a local PostgreSQL service in `deploy/`, a migration runner,
  example configuration, TLS settings, structured logs, and liveness and
  readiness endpoints. Run HTTP, listeners, allocator, outbox and recovery
  workers under one cancellation context. Drain them on shutdown.
- [x] Define test doubles for the GitHub adapter, Multipass executable and
  clock. Test both implementations of the protocol against shared JSON
  fixtures, including duplicates, unknown fields, stale epochs and bad units.
- [x] Configure fast checks on independent CI runners. Include Go race tests,
  Cargo tests, formatting, linting and migrations on an empty PostgreSQL
  database. Keep live VM and GitHub tests separately opt-in.

**Scope** — HTTP and the agent gateway are active. Lifecycle tests use
stand-ins for the listener, allocator, outbox and recovery workers. Their
live implementations arrive with C, E and G. The local checks include
PostgreSQL and [two server starts](tests/e2e/heartbeat.py). Hosted checks
still need a GitHub Actions run.

**Exit** — A clean checkout can start the server, exchange a simulated
heartbeat, restart against the same database, and run local tests without
a GitHub installation or hypervisor.

### B · Prove the Ubuntu VM lifecycle

**Status** — Adapter and offline tests implemented. [The qualification
guide](images/ubuntu/README.md) describes the opt-in live runs. No host
or driver has passed the live exit criteria yet. The Rust tests simulate
Multipass and use a real SQLite journal. The recipe check uses stubbed Docker.

- [ ] Start with [Multipass 1.17.2](https://github.com/canonical/multipass/releases/tag/v1.17.2).
  Record client and daemon versions, driver and privileges. Test macOS QEMU,
  Linux QEMU/KVM, and Windows HCS separately. Never change a host's global
  driver automatically. Use the [agent commands](PROJECT.md#agent-commands).
- [x] Build `images/ubuntu/runner.yaml` and a versioned provisioner for
  Ubuntu 24.04. Install a non-root runner account, checksummed x64 or ARM64
  runner, Git, common toolchains, Docker Engine, Buildx and Compose.
- [ ] Collect the exact tool versions from a live report and verify Docker
  access as the runner account.
- [ ] Prepare the stopped base outside job leases. Ensure clones get unique
  machine and SSH identities. Keep credentials, job workspaces, runner
  registrations and host mounts out of the base. Retain the previous
  revision until the replacement passes its smoke test.
- [x] Implement the Rust adapter with argument arrays, bounded output,
  deadlines, structured inventory parsing and typed errors. Journal the
  intended name before starting a clone. Only [clone a stopped template](https://canonical.com/multipass/docs/latest/reference/command-line-interface/clone/).
  On timeout, inspect by exact name because the daemon may still be working.
- [ ] Validate boot, cloud-init completion, clock, DNS, outbound HTTPS,
  architecture, Docker daemon, tool manifest and 20 GiB of free workspace.
  Budget 2 vCPUs, 4 GiB guest RAM and a full 40 GiB virtual disk per clone
  plus host overhead. Verify guest sizes and physical disk growth.
- [ ] Check targeted [permanent deletion on 1.17.2](https://github.com/canonical/multipass/blob/v1.17.2/docs/reference/command-line-interface/delete.md)
  against installed help. Never use global purges. Verify absence before
  releasing the slot. Preserve unrelated VMs, including ones with a similar name.

**Exit** — Two independent clones run the fixture, have distinct identities,
and share no marker file, Docker volume or writable workspace. Capture time
and disk growth. If a driver cannot clone reliably, test fresh provisioning
into the same pool. Keep a failing host offline.

### C · GitHub integration and demand discovery

**Status** — [GitHub discovery](docs/github-discovery.md) is implemented
and tested against simulated GitHub endpoints and sessions with PostgreSQL.
It is disabled by default. Configured servers advertise zero capacity.
The single-slot allocator and acquisition path are exercised in tests only.
No live runner provisioning, JIT delivery or credit holds are active.

- [x] Implement GitHub App setup with sign-in, repository selection and
  architecture enablement. Check label conflicts, persist
  installation IDs and keep App keys server-side.
- [x] Evaluate and pin [actions/scaleset v0.5.0](https://github.com/actions/scaleset/releases/tag/v0.5.0)
  behind the adapter. Exercise session creation, capacity changes, idle
  polls, reconnect and duplicate delivery. Create one repository-scoped set
  per enabled architecture. Reconcile stored IDs at startup. Never take over
  a similarly named set belonging to another owner.
- [x] Start with outbound polling. Implement bounded REST scans of recent
  queued and running workflow runs and their jobs with pagination, overlap,
  rate-limit backoff and attempt tracking. Test what a listener sees at zero
  advertised capacity. Rotate free discovery capacity among eligible sets
  when needed. A slot can back at most one outstanding grant across sets.
  Resolve the previous poll and acquisition before rotating the grant.
- [x] Implement the [listener callback](https://github.com/actions/scaleset/blob/v0.5.0/listener/listener.go).
  Persist request IDs and acquisition intent before external calls.
  Acquire only approved requests within reserved capacity. Record returned
  IDs and subsequent statistics. Handle nil polls and initial statistics.
  Return success only after durable processing. Never hold the listener
  open for a VM boot. Reconcile an uncertain acquisition before retrying.
- [x] Optionally ingest signed events at `POST /github/webhooks`. Validate
  the original body, deduplicate delivery IDs, acknowledge after commit and
  let REST repair missed events. Exercise repository removal and suspension.
  If scale sets prove unusable, evaluate the REST JIT/webhook adapter from
  PROJECT.md section 3 separately. Never run both against the same label.
- [ ] Verify Administration write, Metadata read and Actions read against a
  disposable GitHub installation. Confirm both remote labels, actual
  zero-capacity listener behavior, REST recovery, cancellation, access
  removal and reconnect with webhooks disabled.

**Exit** — With webhooks disabled, discover a newly queued job from zero
capacity. Use a single test grant and the Phase E reservation store to
exercise acquisition and cancellation. Connect live execution in F. Save
redacted fixtures for request and cancellation. Add start and completion
fixtures in F. If discovery fails, resolve this before relying on it for
multi-repository fairness.

### D · Rust supervisor, CLI and warm pool

**Implemented and tested offline.** See the [agent guide](docs/agent.md).
The benchmark returns guest timings and `credits` reads the linked account
in E. Assignment snapshots exercise the local claim lifecycle.
GitHub capacity remains zero until reservation and runner delivery are ready.

- [x] Implement `forge login` with browser approval and revocable tokens,
  `doctor` using B, and `benchmark` in a disposable clone. Run the supervisor
  as the Multipass user. Use a user-only Unix socket or Windows named pipe
  for local control so pause and stop work offline.
- [x] Add `contribute` limits, `status`, `pause`, `resume`, `stop` and
  `credits`. Support `--ac-only` with per-OS power checks. If power state is
  unknown when this flag is set, suspend new work and explain why.
- [x] Implement a single serialized inventory loop. Apply the
  [pool policy](PROJECT.md#warm-pool-policy) after startup, heartbeat, claim,
  cleanup, template rotation, power changes and resume. One refill at a
  time. Ready VMs have no credentials, repository assignment or charge.
- [x] Reconcile the journal, daemon inventory and outstanding server leases
  before offering slots. Claim a ready clone first, then a compatible
  preparing instance, then a vacant slot. Mark it claimed immediately.
  Recheck guest health before JIT. Never return a claimed VM to standby.
- [x] Pause and disconnect stop replenishment. Pause and AC loss retire
  standby VMs and drain running work. Stop terminates owned jobs and idle
  VMs. After wake, check deadlines before scheduling. Quarantine uncertain
  instances until ownership and active jobs are known.
- [ ] Opt-in host verification after Phase B qualification. Exercise real
  Multipass, guest benchmarks, power changes and recovery on each target OS,
  including the Windows named pipe. Record driver and template revisions.

**Two-slot test with one standby VM.** Two full disks and a stopped
template reserve 120 GiB of a 140 GiB contribution. These states assume
CPU, memory and host free space also allow two slots.

| Event | Preparing | Ready | Claimed | Retiring | Vacant |
| --- | ---: | ---: | ---: | ---: | ---: |
| Pool settled | 0 | 1 | 0 | 0 | 1 |
| A claims and refill begins | 1 | 0 | 1 | 0 | 0 |
| B claims that preparing clone | 0 | 0 | 2 | 0 | 0 |
| A finishes, deletion pending | 0 | 0 | 1 | 1 | 0 |
| A deletion confirmed, refill begins | 1 | 0 | 1 | 0 | 0 |
| Replacement ready | 0 | 1 | 1 | 0 | 0 |

**Exit** — Repeat with duplicate offers, two claims for one slot, failed
health checks and an agent restart. Test zero and oversized targets,
unplugging, shrinking limits and daemon timeouts. No extra allocation,
standby runner registration or deletion outside the journal.

### E · Atomic reservations and baseline credits

**Implemented and tested offline with PostgreSQL.** See the
[accounting guide](docs/credits.md). The simulated listener exercises
funded acquisition. Live capacity stays at zero until F. The guest probe
measures one clone. Multi-slot tests use synthetic calibrations.

- [x] Establish a consistent lock order for accounts by ID, repository,
  device slot and lease. Check leader epoch, session, inventory revision,
  concurrency, template, health and spendable balance in the transaction.
  Refresh and retry after a conflict. Keep network calls outside row locks.
- [x] Snapshot benchmark and rate inputs, hold the full authorized ceiling,
  create the lease and enqueue the next action atomically. Advertise
  the allocation only after commit. A discovery poll by itself neither
  authorizes an acquisition nor creates a hold. Before acquisition, convert
  that grant into a funded reservation or decline the work.
- [x] Keep offer, VM startup, registration, runtime and reconciliation
  deadlines distinct. Release funding for a confirmed no-start. Keep
  ambiguous physical slots unavailable until removal is confirmed.
  Accounting and VM cleanup may finish in either order.
- [x] Use the versioned suite and weights in [PROJECT.md section 6](PROJECT.md#6-compute-credits-and-hybrid-pricing).
  Set the reference machine to 1.0, repeat each component, and retain
  medians. Require calibration at the approved size and concurrency.
  Start with measured FCUs only. Enable historical pricing in H.
- [x] Use fixed-point intermediates. Round the hold up to a microcredit
  from authorized minutes times the speed cap. Calculate the final charge
  from confirmed GitHub times, round once, and cap at the hold. Post both
  sides and resolve the hold in one transaction. Track gross usage for
  self-funded jobs and consume the repository budget once, with zero net
  account transfer. Correct mistakes with compensating entries.

**Exit** — With 30 credits available, two simultaneous 20-credit requests
on different slots permit at most one hold. Replaying settlement after a
crash posts once. With a 10-credit hold, 150 seconds at 1.0 costs 2.5
and releases 7.5. Queueing, pool preparation, boot, confirmed host failure
and never-started jobs consume zero.

### F · First real job

**In progress.** The [single-slot pilot](docs/pilot.md) is implemented and
tested with simulated GitHub and Multipass. The checklist includes live
acceptance. Keep the milestone open until the evidence below is recorded.

Limit the pilot to one test installation, one repository, one native label,
one slot, and one warm guest. Use the normal lease and accounting path from
day one. With only one eligible candidate, the scheduler has no ranking
decision to make yet.

- [ ] Build the minimal operator screens for GitHub setup, pairing approval,
  balance seeding, label status and active leases. Configure a reachable LAN
  TLS endpoint. Prove the path with no public webhook endpoint.
- [x] Connect the adapter to reservations. A demand hint wakes the scheduler.
  A committed reservation permits acquisition. Confirm assigned demand before
  dispatching an offer. Release unused reservations once no-start is certain.
- [x] After `guest_ready`, recheck the current owner, slot, architecture,
  device session and lease. Call `GenerateJitRunnerConfig` once. Transfer
  the payload via standard input into a restrictive temporary guest file.
  The bootstrap consumes and removes it, launches the official runner as
  the runner user, and reports startup. Keep secrets out of logs and traces.
- [x] Persist the actual assignment and reconcile its final state from
  GitHub. The guest process exiting is a cleanup signal. The GitHub
  conclusion and timestamps determine the job outcome and charge.
- [ ] Destroy the claimed VM, confirm inventory absence, retire stale runner
  registration, and refill. Verify the runner ID, VM ID and lease all change
  next time. Retry the same test with `--warm-vms 0`.

Proposed fixture in the test repository, assuming a Linux ARM64 node and
a template with Git and Docker access for the runner user:

```yaml
name: Forge smoke
on: workflow_dispatch
permissions:
  contents: read
jobs:
  smoke:
    runs-on: forge-linux-arm64
    timeout-minutes: 10
    steps:
      - uses: actions/checkout@v4
      - name: Verify the guest and checkout
        run: |
          test "$(uname -s)" = Linux
          test "$(uname -m)" = aarch64
          git rev-parse --verify HEAD
          test ! -e /tmp/forge-previous-job
          touch /tmp/forge-previous-job
      - name: Verify disposable Docker state
        run: |
          docker info
          if docker volume inspect forge-previous-job >/dev/null 2>&1; then
            exit 1
          fi
          docker volume create forge-previous-job
          docker run --rm alpine:3.21 uname -m
```

**Exit** — Dispatch twice in sequence. Both succeed. Neither finds prior
state. Save a redacted timeline of demand, hold, claim, JIT, assignment,
GitHub completion, settlement, deletion and refill. Repeat on x64 with
the label and expected architecture changed to `forge-linux-x64` and
`x86_64`. Separately run an existing compatible workflow with only the
label changed to prove the intended developer experience.

### G · Fair scheduling, backpressure and recovery

**Implemented and tested offline.** See [network setup and verification](docs/network.md).
The two-repository PostgreSQL fixtures use simulated devices and GitHub
sessions. Live matrix execution, host interruption and cold startup p95
remain acceptance checks.

- [x] Make one allocator responsible for all repositories and architectures.
  Use PostgreSQL advisory locks on dedicated connections for the allocator
  and each listener. Increment a persistent epoch on takeover. On lock
  loss, cease new decisions and fence writes from the previous owner.
- [x] Build two pure functions, one for [DRF allocation](PROJECT.md#5-two-stage-scheduling)
  and one for placement. Snapshot a common resource denominator. Count
  each active reservation through cleanup once. Unclaimed warm VMs consume
  local capacity without adding a repository share. Reject infeasible
  architectures, stale inventory, unhealthy nodes, missing benchmarks,
  expired offers and insufficient budgets before ranking.
- [x] Normalize each placement input to 0–1. Default unknown reliability
  to neutral. Record the input values and tie-break for every selection.
  Use observed host interruptions, residual resource fit, warm readiness,
  network measurements and recent service relative to offered capacity.
- [x] Implement bounded retries with jitter, per-node boot limits, and
  throttling for GitHub rate limits. Run reconciliation at startup,
  reconnect, periodically, and on state changes. Make a received job
  completion terminal for that attempt even if queued events arrive later.

Allocation loop, operating on a single consistent snapshot per pass:

```text
for each set:
    uncovered = max(0, TotalAssignedJobs - distinct_dispatched_or_live_leases)
    dispatch at most uncovered already-funded reservations
    reconcile pending acquisitions before granting additional capacity
while a feasible unmet request and an uncommitted slot exist:
    choose repository by (lowest dominant share, oldest demand, stable repo ID)
    choose its oldest feasible architecture
    rank eligible nodes by descending weighted score, then least recent use
    reserve ONE slot and hold funds atomically or refresh on conflict
    decrement uncovered demand or pending grant need exactly once
    update that repository's allocated resources and the node's availability
    signal the listener or dispatcher according to acquisition state
```

Use the [scale set statistics](https://github.com/actions/scaleset) for
assigned demand. Counts include running jobs. Pending acquisitions and
queued hints must not inflate that number. Distinguish demand already
assigned but missing a runner from a request still awaiting acquisition.
Never reacquire an already assigned request just to replace lost capacity.

**Deterministic scheduling tests**

| Fixture | Expected decision |
| --- | --- |
| 100 vCPU, 200 GiB. A holds 30 vCPU and 20 GiB. B holds 10 vCPU and 80 GiB. Disk shares are below 30%. | A at 30% wins over B at 40% if feasible. |
| Only ARM64 machines are free. The lowest-share repository requests x64. | Skip it this pass, serve feasible ARM64 work and show the x64 wait reason. |
| Reliability, fit, locality, network and fairness are 0.9, 0.8, 1, 0.6 and 0.5. | The score is 0.825 with weights 35%, 25%, 20%, 10%, 10%. |
| Five assigned, two busy, one starting, two ready but unclaimed standby VMs. | Dispatch two more funded offers. Do not count standby as assigned work. |
| Two listeners report work for the same slot and both see available funds. | One reservation commits. The other refreshes and waits or selects a different slot. |

**Exit** — Two repositories can run competing matrix jobs across two
nodes. Remove one node, restart the server and deliver events out of order.
No double booking, unbounded launches, duplicate settlement, lost busy
lease or automatic replay of an execution is allowed.

### H · Hybrid pricing, dashboard and observability

**Implemented and tested offline.** See [pricing and replay](docs/credits.md#hybrid-pricing)
and the [operator guide](docs/operations.md). Synthetic reference work
exercises the validation thresholds. Live reference comparisons, GitHub
authorization and Multipass measurements still need qualification.

- [x] Compute workload-adjusted speed from versioned reference traces.
  Fall back to the general benchmark when the workload is unknown. Keep
  estimates in shadow mode until compared with actual reference work.
- [x] Match prior runs by repository, workflow revision, job, matrix
  variant and compatible environment. Exclude the current attempt,
  partial work and materially different inputs. Use the median measured
  FCU value before historical adjustments. Store confidence, sample size,
  classification, cutoff and model version so replay reproduces the price.
- [x] Use the [pricing rule](PROJECT.md#pricing-rule). Start with zero
  history confidence for insufficient or incomparable data. Set confidence
  to zero for early failures, timeouts and cancellations. For missing
  outcomes, reconcile until a configured deadline, then release the hold.
- [x] Expose the following proposed UI and API contracts. Use GitHub
  sign-in for people, installation-scoped authorization for repositories,
  and device tokens for agent-only endpoints. Audit changes to budgets,
  grants, membership, drains and revocation.

| Surface | Proposed operations | What the user should be able to see or do |
| --- | --- | --- |
| Setup | `GET /repositories`, `POST /repositories/{id}/settings` | Select installation, architecture, funding account, concurrency and budget. Show valid YAML and maximum hold. |
| Enrollment | `POST /v1/devices/enroll`, browser approval, `/v1/agent` | Exchange a short-lived pairing request once. Show agent identity and session state. |
| Machines | `GET /nodes`, `POST /nodes/{id}/drain`, `POST /nodes/{id}/revoke` | Inspect limits, heartbeat, driver, template, benchmark, pool counts, cleanup failures and active work. |
| Queue and runs | `GET /jobs`, `GET /leases/{id}` | Show demand versus actual assignments, blocked reason, timing, placement explanation and GitHub links. |
| Credits | `GET /accounts/{id}/ledger`, `POST /accounts/{id}/grants` | Show held, available, earned and spent amounts, calculation inputs, release reason and corrections. |

- [x] Export metrics for queue age, warm hits, on-demand starts, refill
  latency, VM disk/memory growth, interruption rate, orphan count, credit
  settlement lag and ledger balance. Keep high-cardinality IDs in traces
  and structured logs. Link by lease, command and runner ID. Keep workflow
  logs in GitHub and collect only redacted, short-lived runner diagnostics.
- [x] Add operator instructions for a stalled queue, unavailable Multipass,
  a stuck registration, an unlinked job, a disputed charge, image rollback,
  and PostgreSQL backup and restore.

**Exit** — The dashboard explains a blocked job, distinguishes a warm hit
from an on-demand boot, and reproduces the final debit. For a historical
estimate of 10 and confidence 0.75, both 10 minutes at 1× and 5 minutes
at 2× cost 10 credits. Six minutes at 2× costs 10.5. The hold always caps
the result. Changing the model does not rewrite settled history.

### I · Compatibility, rollout and rollback

- [ ] Start with the approved Mac configuration. Add Linux and Windows
  individually. Run B, D and F on each host driver. Verify ARM64 and
  x64 guest binaries, image manifests and services. Mark unsupported
  combinations unavailable. Treat Windows ARM and alternate Mac drivers
  as separate qualification targets.
- [ ] Run Docker build and Buildx, Compose, a job container, a container
  action, and a PostgreSQL service with a readiness check. Test bind mounts,
  service networking, artifact upload and job cancellation. Run a second
  job to check isolation. Test ordinary shell steps with no Docker build.
- [ ] Compare cold provisioning, on-demand clones and warm targets 0, 1,
  and 2 at equal host limits. Record sample count, median and p95, idle
  memory, peak disk, cleanup duration and queue time. Separate guest boot
  from GitHub registration. Test external BuildKit cache only after capturing
  an uncached baseline.
- [ ] Roll forward by template revision. Drain a single node, qualify it,
  then expand. If checks fail, stop offers, drain active jobs, retire unused
  clones of that revision, restore the previous supported template and
  requalify. Avoid simultaneous template replacement if disk limits would
  be exceeded.
- [ ] For a full rollback, disable new allocations, reconcile issued JIT
  credentials and holds, retire Forge-owned runners, and restore the
  previous workflow label for subsequent runs. Keep the ledger and audit
  history. Never bulk-delete user VMs or rerun failed jobs automatically.

**Exit** — Publish a tested matrix by host OS, driver, architecture and
template revision. Attach a benchmark report, failure-test results, and
a demonstrated rollback to the release. Record unsupported combinations
instead of inferring support from the existence of a platform driver.

## 5. Release checks

### Recovery matrix

Exercise each failure with a deterministic test double first. Repeat the
VM and network cases on real hosts. Use the 15-second heartbeat, 45-second
absence threshold and 90-second on-demand startup budget as initial values
from PROJECT.md. Measure before tuning them.

| Injected failure | Expected behavior | Evidence to keep |
| --- | --- | --- |
| Agent loses power before JIT | Stop assigning work, reconcile the VM on return, release unused funds, remove any claimed clone. | Lease journal, slot inventory and hold resolution |
| Server crashes between JIT generation and acknowledgement | Quarantine the launch, match GitHub state and agent inventory, issue no duplicate credential. | Unique launch intent and registration count |
| Agent disconnects during a job | Mark unavailable after missed heartbeats. Allow a bounded active job to finish. Never infer failure solely from silence. | GitHub conclusion and watchdog deadline |
| Multipass command times out but creates a VM | Reconcile by journaled name. Do not advertise that slot until its actual state is known. | CLI result, inventory and cleanup receipt |
| GitHub cancels during offer, startup or running | Stop unneeded provisioning or let the runner cancel. Release no-start funds or settle confirmed elapsed work once. | Attempt timestamps and one terminal settlement |
| Database connection or allocator lock is lost | Stop reservations and settlement. Elect a current owner, reconcile, then resume. Reject stale commands. | Leader epochs and transaction audit |
| Duplicate, delayed or missing GitHub event | Deduplicate, preserve terminal states, and repair missing facts through REST. | Receipt keys and final attempt row |
| Agent is paused, revoked, or unplugged on AC-only | Stop refills and offers, remove standby, drain where permitted. Revocation invalidates the session and requests teardown. | Zero advertised capacity and final inventory |
| All test VMs are removed | Only the expected stopped templates and unrelated user VMs remain. No orphan registrations, unbalanced postings or leaked holds. | Before/after inventory and ledger reconciliation |

### Evidence required for each milestone

- **Every change** — Run the relevant unit, contract and PostgreSQL tests.
  Provide a reproducer for regressions. Include migration and recovery
  behavior whenever a persisted state or protocol changes.
- **First live job** — Keep one redacted timeline for each startup path,
  one cancellation, and two successive isolated runs. Require matching
  counts of acquired demand, leased slots, registered runners and settlements
  after accounting for explicit no-start releases.
- **Network pilot** — Test at least two distinct nodes and two repositories.
  Require zero double allocations, duplicate charges, standby registrations,
  reused claimed VMs, or deletions of unrelated VMs. Compare the observed
  cold startup p95 to the provisional budget and document any re-tuning.
- **Operational handoff** — Verify server restart, agent restart, recovery
  after sleep, image rollback and restore from a PostgreSQL backup. The
  operator must be able to diagnose a blocked queue from the dashboard.

### Deferred decisions

Keep the [infrastructure roadmap](PROJECT.md#10-infrastructure-roadmap)
conditional. Revisit Firecracker only after measuring Linux VM overhead.
Introduce Redis, Kafka, Kubernetes, etcd, NATS JetStream or adaptive failure
detection only when the corresponding trigger in PROJECT.md is measured.
Keep native macOS and Windows jobs outside the two Linux runner labels.

Before the first live run, record the actual Multipass driver, guest
revision, GitHub App permissions, scale-set behavior with no webhooks,
maximum runtime, credit cap, and reconciliation deadline. Treat unknown
behavior as an experiment with a recorded result, never as a passing test.
