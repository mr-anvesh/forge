# Forge

**Architecture proposal · December 2026**

See the [implementation plan](IMPLEMENTATION_PLAN.md) for the build order,
component contracts, and acceptance tests.

Forge pools trusted machines on a personal network into one set of
self-hosted GitHub Actions runners. A Go server coordinates capacity and
a Rust agent on each machine enforces local resource limits. GitHub
orchestrates the workflows.

**Use [Multipass](https://canonical.com/multipass) and a per-node warm VM
pool on macOS, Windows, and Linux.** The Rust agent boots clean Ubuntu VMs
ahead of demand. Each VM has Docker Engine, BuildKit, development tools,
and the official GitHub Actions runner installed. It stays unregistered
until Forge assigns a lease. After one job, destroy the VM and its disk.
Replenish the pool from a stopped template as resources permit.

Validate the design with the cross-platform tests in section 12.
Keep Firecracker as a possible Linux optimization if measured startup
time or resource overhead justifies maintaining a second backend.

The current scope covers builds, linting, tests, container images, and CI
artifacts. Production deployment is out of scope.

## 1. What using Forge feels like

### For a repository owner

Install the Forge GitHub App on selected repositories, choose supported
architectures, and set an account budget and concurrency limits.
Forge checks access and label conflicts, registers a GitHub runner scale set,
and shows available capacity and the maximum charge per job. After this
one-time setup, a compatible job needs just one change.

```diff
 jobs:
   test:
-    runs-on: ubuntu-latest
+    runs-on: forge-linux-x64
     steps:
       - uses: actions/checkout@v4
       - run: make test
```

GitHub still handles triggers, matrices, dependencies, approvals, cancellation,
logs, checks, caches, and artifacts. Each matrix job consumes one runner.

### Choosing a runner

| Workflow setting | Eligible execution environment |
| --- | --- |
| `runs-on: forge-linux-x64` | Ubuntu x86-64 VM on a compatible x86-64 host |
| `runs-on: forge-linux-arm64` | Ubuntu ARM64 VM on a compatible ARM64 host, including Apple Silicon |

These labels describe binary compatibility. A job never pays extra or
gets priority for landing on a faster machine. If no matching node is
available, leave it queued and show the reason.

Both labels run Linux jobs, including when the host runs macOS or Windows.
Shell steps run directly in Ubuntu unless the workflow specifies a job
container. A workflow requiring Xcode or native Windows APIs needs a
different runner. Check third-party actions and images for ARM64 support.

Start with **2 vCPUs, 4 GiB of guest RAM, and 20 GiB of writable workspace**
per job. Size the virtual disk for the workspace plus Ubuntu, tools, Docker
layers, and free space. Track host overhead separately. Publish a versioned
tool manifest for each architecture.

### For a contributor

The CLI lets a contributor set limits for a session. The live commands
below assume a [qualified stopped template](images/ubuntu/README.md).
Run local controls in another terminal while contributing.

```sh
forge login
forge doctor
forge benchmark --live
forge contribute --live --cpu 6 --memory 12GiB --disk 140GiB \
  --max-jobs 2 --warm-vms 1 --ac-only
forge status
forge credits
forge pause
forge resume
forge stop
```

Login prints a URL and a single-use approval code. After browser approval,
the CLI saves a revocable device credential. The agent opens an outbound
authenticated WebSocket over TLS, with plaintext allowed on numeric loopback.
`doctor` checks the Multipass client, local daemon, driver, inventory
access and per-instance purge support. Qualify each template with two
disposable test VMs. Confirm the guest architecture, tool manifest,
Docker access, DNS, and outbound HTTPS to GitHub before offering slots.
The host needs Multipass. Docker Desktop is optional.

The [agent](docs/agent.md) reports guest timing medians, the calibration
date and the single-clone configuration. [Phase E](docs/credits.md)
normalizes approved measurements on the server. `credits` shows linked
account balances. Multi-clone measurements and a user-facing breakdown of
each job's cost remain future work.

Limits apply to the **whole contribution**, including standby VMs and runtime
overhead. The example keeps one unused VM ready within a two-slot budget.
While one job runs, the agent can prepare a replacement in the second slot.
While two run, replenishment waits for cleanup. `--warm-vms 0` boots on demand.

`status` shows the target, preparing, ready, busy, and remaining slots
alongside the limiting resource. Pausing or unplugging in AC-only mode stops
offers and replenishment, removes unused VMs, and drains active jobs.
Reducing limits retires surplus standby VMs first. `stop` immediately shuts
down all Forge job and standby VMs and warns that active jobs may fail.
Local controls work even when Forge is unreachable.

## 2. Network and execution model

The operator controls all enrolled machines and trusts their administrators
with the code and credentials used by each job. Only enable repositories
and workflows suitable for that network. Keep unreviewed fork code off
these runners. See [GitHub's self-hosted runner guidance](https://docs.github.com/en/actions/reference/security/secure-use).

Each agent advertises the verified guest architecture, template revision,
Multipass version, driver, and available capacity. The server can drain or
remove a device. Only advertise a slot when it supports the full contract
of its label. A failed VM health check takes the slot offline. Never run
the job directly on the host as a fallback.

Use the default VM network and outbound connections. The server talks to
the Rust agent, which controls its local Multipass daemon. The guest
contacts GitHub directly. No inbound connection to the guest from GitHub
or LAN bridge is required. If the server has no public ingress for GitHub
webhooks, use outbound scale set polling and API reconciliation. Treat
webhooks as optional hints in that configuration.

## 3. System architecture

```mermaid
flowchart LR
    Users[Maintainers and contributors] -->|Browser| Server
    subgraph Forge
        Server[Go web app and API]
        Scheduler[DRF scheduler and scale set listeners]
        Credits[Usage and settlement]
        DB[(PostgreSQL)]
        Server <--> DB
        Scheduler <--> DB
        Scheduler --> Credits
        Credits <--> DB
    end
    GitHub[GitHub Actions] -->|App webhooks| Server
    Scheduler <-->|Scale sets and JIT| GitHub
    subgraph Node[Trusted network machine]
        Agent[Rust supervisor] --> MP[Local Multipass CLI and daemon]
        MP -->|Clone and boot| Pool[Unused Ubuntu VMs]
        subgraph Guest[Disposable Ubuntu VM]
            Runner[One-job GitHub Actions runner] --> Shell[Shell and build tools]
            Runner --> Engine[Docker Engine and BuildKit]
        end
        Pool -->|Claim once per lease| Guest
        MP -->|Start on demand if pool is empty| Guest
        Guest -->|Destroy after job| MP
    end
    Agent <-->|Outbound control channel| Server
    Runner <-->|Job, logs and result| GitHub
```

| Area | Decision |
| --- | --- |
| Execution | Use [GitHub's official runner](https://github.com/actions/runner) unchanged inside each Ubuntu VM. GitHub evaluates YAML and the runner executes steps. |
| Autoscaling | Use GitHub's [Go scale set client](https://github.com/actions/scaleset) for sessions, job acquisition, and just-in-time (JIT) runner configuration. Forge allocates physical capacity. |
| Identity | Use a GitHub App for installation access and webhooks, GitHub sign-in for people, and separate credentials for devices. |
| Main server | One Go binary with a server-rendered dashboard, HTTP API, scheduler, and workers. The Go client integrates directly. |
| Coordination | PostgreSQL holds durable state, leases, credit entries, and pending commands. Transactions arbitrate conflicting reservations. |
| Host software | The Rust agent calls the local Multipass CLI with explicit arguments and parses JSON for inventory. Keep VM commands behind one adapter. |
| Docker builds | Use Docker Engine's built-in BuildKit support. A separate build service is unnecessary for the initial setup. |

[Actions Runner Controller](https://github.com/actions/actions-runner-controller)
fits Kubernetes worker pools. The standalone client lets Forge provision
nodes without enrolling them in a cluster. The client is in **public
preview**. Pin a tested version and isolate it behind a Go interface for
capacity reporting, demand updates, runner creation, and cleanup.

If preview access or stability blocks the pilot, an alternative adapter can
consume [`workflow_job` webhooks](https://docs.github.com/en/webhooks/webhook-events-and-payloads#workflow_job)
and use [repository JIT registration](https://docs.github.com/en/rest/actions/self-hosted-runners#create-configuration-for-a-just-in-time-runner-for-a-repository).
That approach needs explicit queue reconciliation. Run one autoscaler per
target to avoid double provisioning.

## 4. One runner per job

1. **Register.** Create a repository-scoped scale set for each enabled
   architecture. Bind it to a funding account. Reject ambiguous labels
   and conflicting runner scopes.
2. **Allocate.** Rotate unclaimed capacity across eligible scale sets so
   zero-capacity sets can discover demand even without webhooks. Use queued
   events as hints when available. Run the two scheduling
   stages in section 5. In one transaction reserve resources, snapshot the
   price, place a credit hold, and create an expiring lease. Advertise
   each slot to only one set.
3. **Acquire.** Use the [scale set listener](https://github.com/actions/scaleset/blob/main/listener/listener.go)
   and `AcquireJobs` within the allocation. Persist decisions before
   acknowledging messages. Send the agent the lease ID, generation,
   architecture, resource limits, deadline, and template revision.
4. **Claim.** The agent checks the local budget and atomically binds a
   matching warm VM to the lease and generation. If none is ready, use
   a compatible clone already starting or boot one on demand. Recheck
   guest health before acknowledging readiness. If capacity is gone,
   decline the offer and release the unused reservation and hold.
5. **Register the runner.** Once the guest is ready, recheck lease
   ownership and call `GenerateJitRunnerConfig` with a unique runner name.
   Send the configuration once over the authenticated agent connection.
   The agent passes it to the bootstrap inside this clone only.
   Keep the GitHub App signing key and installation token on the server.
6. **Run.** Start the official runner using the JIT configuration. It
   connects directly to GitHub for assignment, checkout, logs, and results.
   Match the GitHub runner identity and job attempt to the lease before
   selecting workload history for pricing.
7. **Reclaim.** On completion, cancellation, or expiry, stop and permanently
   delete the job VM, verify its removal, remove stale runner registrations,
   and release the slot. Trigger a pool refill. Never reuse a claimed VM,
   even if registration failed or the job was canceled before it started.
   Reconcile GitHub status and credit settlement independently of cleanup.
   A local watchdog enforces the deadline even during a server outage.

**Forge schedules capacity. GitHub selects the job.** Every runner in a
scale set must be able to run any eligible job in that set.

## 5. Two-stage scheduling

### Stage 1 · Dominant Resource Fairness (DRF)

Allocate the next runner to the eligible **repository** with the lowest
dominant share. Count each repository's reservations across both architectures
in the same allocation pass.
[Dominant Resource Fairness](https://www.usenix.org/conference/nsdi11/dominant-resource-fairness-fair-allocation-multiple-resource-types)
accounts for CPU, memory, and disk together. With a single uniform profile
it favors the repository holding fewer slots. The same rule handles varying
resource allocations if job sizes change.

```text
share(repo) = max(allocated_vCPU / total_vCPU,
                  allocated_RAM  / total_RAM,
                  allocated_disk / total_disk)
```

Use a common snapshot of total schedulable CPU, RAM, and writable disk
across the network in each scheduling pass. Include occupied capacity and
deduct host reserves.
Count each live reservation once from allocation through cleanup, including
starting and busy runners. An unclaimed warm VM occupies local resources
but has no repository share. Claiming it uses the existing slot. Never
divide by free capacity. Defer requests
for resources with zero total capacity.

1. Consider repositories with uncovered demand, sufficient budget, room
   under repository and funding-account concurrency limits, and at least
   one feasible device. A larger budget cannot buy higher priority.
2. Pick the smallest share, breaking ties by oldest pending demand and
   then stable repository ID. Choose its oldest feasible architecture request.
3. Run Stage 2, reserve one runner, update the share, and repeat. On a
   reservation conflict, refresh the snapshot and retry. Skip infeasible
   requests without blocking others. Track wait time for scarce architectures.
4. Rebalance as jobs finish. Never preempt active builds to equalize shares.

For example, with 100 vCPUs and 200 GiB of RAM, A holds 30 vCPUs and 20 GiB,
while B holds 10 vCPUs and 80 GiB. Assuming disk shares below 30%, A's
dominant share is 30% and B's is 40%. A receives the next feasible runner.
This is a discrete, placement-constrained application of DRF. Indivisible
slots and changing node availability can prevent an exact fair split.

### Stage 2 · Device filtering and scoring

Filter by guest architecture, daemon readiness, template compatibility,
heartbeat, power policy, health, and remaining CPU, memory, disk, and job
limits. Include runtime overhead. The agent enforces the tighter of configured
and locally available resources. The server cannot raise limits.

Require a current benchmark for the configured runtime, resource allocation,
and concurrency. Count each slot once. Reliability affects placement and
never multiplies the credits earned for a completed job.

Score eligible devices using inputs normalized to the range 0–1. Start with
the following weights, then tune against measured outcomes.

| Signal | Weight | Higher score means |
| --- | ---: | --- |
| Reliability | 35% | Fewer observed host interruptions, excluding ordinary test failures |
| Resource fit | 25% | Less unusable capacity left after placement |
| Image locality | 20% | A compatible warm VM is ready, followed by a preparing clone, then a local stopped template |
| Network performance | 10% | Faster observed startup and transfers |
| Contributor fairness | 10% | Less recent work relative to offered capacity |

Pick the highest weighted sum, breaking ties by least recent assignment.
Give new devices a neutral reliability estimate and bounded initial
concurrency. Treat self-reported resource and network figures as hints.

### Scaling and backpressure

Use GitHub's `TotalAssignedJobs` as the desired runner count, including
running jobs. Subtract dispatched, starting, registered, and busy runners
once per lease. Unclaimed pool VMs are spare capacity, never registered
runners or fulfilled GitHub demand. Five assigned jobs,
two busy runners, and one starting runner require two more launches.
Use queued hints only to allocate capacity ahead of assignment. Reconcile
hints against GitHub to avoid duplicate reservations and stale holds. When
assignment drops, release excess unlaunched reservations first.

Bound concurrent boots, outstanding offers, API calls, and retries. Keep
excess jobs queued on GitHub. Use exponential backoff with jitter and
respect GitHub's retry guidance. Show distinct reasons for capacity,
policy, and credit delays.

## 6. Compute credits and hybrid pricing

All jobs use the same compute-credit model. Each repository draws from
a funding account. Each node has a contribution account. Both may belong
to the same operator. Track gross usage and earnings for self-funded jobs,
with zero net transfer when the accounts are identical. This lets one
owner compare machines and budget capacity without moving money.

Only an account administrator can link repositories, set budgets, change
allowed triggers, or seed a balance. Keep grants auditable. Credits have
no cash redemption or peer-to-peer transfers.

### Unit of work

One **Forge Compute Unit (FCU)** represents the work performed in one
minute by Forge's versioned reference runner at the baseline allocation.
One FCU costs one credit. A faster machine earns more per minute by
completing more work. The goal is comparable charges for equivalent work
across machines and runtimes.

### How the estimate improves

Roll out the following stages in order. Every job has a benchmark fallback,
including the first run of a new workflow.

1. **Benchmark the runner.** Run a versioned suite under the same image, resource
   limits, and concurrent load used for jobs. For each test, divide device
   throughput by reference throughput, or reference time by device time
   for fixed work. Use medians over repeated runs. A reference score of
   1.0 means one FCU per minute. Use the weighted sum of normalized scores
   as the initial speed factor.
2. **Adjust for workload.** Retain the component scores. Once comparable
   runs support classification, use versioned weights for compilation,
   bundling, storage-heavy tests, and other workloads. For example, if
   fraction `f` of reference time is CPU-bound and the CPU speedup is
   `r`, use `s = 1 / ((1 − f) + f / r)` when all other time is unchanged.
   A 2× CPU with 80% CPU-bound work gives about 1.67× overall speed.
   Use the general suite for unknown jobs. Classify from observed runs and
   reference tests.
3. **Learn recurring job costs.** Compute a robust median of prior comparable
   runs in FCUs, using their measured durations and calibrated speed factors
   before any historical adjustment. Group by repository, workflow
   revision, job, matrix variant, and compatible execution environment.
   Increase confidence with independent devices, sample count, and stable
   estimates. Reduce it when inputs, cache behavior, or runtime change
   materially. A confidence of 1 gives a fixed price for equivalent work.

Proposed initial benchmark weights are 30% Rust/C++ compilation, 20%
JavaScript bundling, 15% compression, 15% memory throughput, 10% disk I/O,
and 10% cryptographic operations. Validate these weights against real jobs.
Recalibrate periodically and after image, limit, or concurrency changes.

### Pricing rule

Let `t` be billable seconds, `s` the calibrated speed factor, `h` the
historical estimate in FCUs, and `c` the confidence from 0 to 1. Set
`c = 0` and `h = 0` when history is missing or incomparable.

```text
measured_FCU = (t / 60) × s
work_FCU     = (1 − c) × measured_FCU + c × h
credits      = min(reserved_credits, work_FCU)
```

Use fixed-point arithmetic and round once to the nearest microcredit.
For a historical estimate of 10 FCUs and confidence of 0.75, assuming
the reservation covers the full charge, these examples show how runtime affects the charge.

| Minutes | Speed factor | Measured FCUs | Credits |
| ---: | ---: | ---: | ---: |
| 10 | 1.0 | 10 | 10 |
| 5 | 2.0 | 10 | 10 |
| 6 | 2.0 | 12 | 10.5 |

### Reservation and settlement

GitHub can assign any eligible job in the set. Reserve a ceiling that
covers every job the runner can receive. Freeze the runner configuration,
benchmark results, maximum speed factor, runtime limit, pricing version,
and history cutoff on the lease. Show the contributor these terms and
the ceiling before acceptance. Store the actual classification and inputs
after assignment so a retry always reproduces the same charge.

1. **Hold.** Multiply the maximum authorized minutes by the configured
   speed-factor cap. Round up to a microcredit and
   bound both FCU estimates by that same ceiling. Lock the
   account and repository budget and reserve this amount atomically with
   the device slot. Decline if either limit is insufficient. Each matrix
   runner needs its own hold.
2. **Measure.** Match GitHub's job attempt and runner identity to the lease.
   Round elapsed time between GitHub start and finish up to whole seconds
   and cap it at the authorized duration. Enforce a local runtime watchdog.
   Pool preparation, idle time, queueing, and startup earn nothing.
   Unclaimed VMs never create credit holds.
3. **Settle.** For a confirmed completion, including a failing test, debit
   the consumer and credit the contributor equally. For a user cancellation,
   timeout, or early test failure, use elapsed work only (`c = 0`) through
   the confirmed stop. Exclude partial runs from completed-job history.
   Release the unused hold.
4. **Recover.** Release the full hold if the job never started or the
   host failed. Reconcile missing completion events against GitHub. If the
   outcome remains unknown at the deadline, release the hold without awarding
   credits. Record corrections as compensating entries.

Use an append-only double-entry ledger in PostgreSQL. Each transfer balances
to zero, including grants from a system account. Enforce one hold per lease,
one terminal resolution per hold, and a unique settlement key for each
GitHub job attempt. Replayed events must never charge or reward twice.
Expose available, held, and pending balances and an itemized history.

## 7. Distributed coordination and recovery

**Consistency.** Keep reservations, authorization, credit holds, and
settlements strongly consistent in PostgreSQL. Device presence, dashboard
statistics, and analytics can lag. If the authoritative database is
unreachable, suspend new allocations and settlement. Running jobs may
continue to their existing deadlines.

**Ownership and retries.** Start with one active DRF allocator and one
listener per scale set. Use dedicated PostgreSQL advisory locks for leader
election. On leadership change, increment a durable generation number.
Require current ownership on every reservation write and reject stale
commands at the agent. Fencing protects Forge state but cannot undo external
actions taken by a running job.

Deliver commands at least once using a transactional outbox and idempotent
handlers. Agents persist accepted command IDs across restarts. Reconcile
GitHub demand, live runners, leases, and credit holds periodically and on
reconnect. Do not assume exactly-once workflow execution.

Start with a 15-second heartbeat, 45 seconds to mark a device unavailable,
and a provisional 90-second startup budget for an on-demand clone. Measure
pool preparation, claim, guest readiness, and JIT registration separately. Prepare new
templates outside job leases. A missing heartbeat means lost contact and
cannot prove that a VM stopped.

| Failure | Response |
| --- | --- |
| No compatible node | Show queue age and reason. GitHub's [queue timeout](https://docs.github.com/en/actions/reference/runners/self-hosted-runners) applies. Never change the architecture automatically. |
| Warm VM fails its health check | Retire it, decline the offer if necessary, and recalculate demand. Back off repeated preparation failures. |
| Declined offer or startup failure | Remove the partial environment, release unused holds and capacity, and recalculate demand. Back off repeated failures. |
| Multipass times out or its daemon restarts | Reconcile the exact instance name with the local daemon. A timed-out command can leave a VM starting. Keep the slot reserved until its state is known. |
| Connection lost after JIT issuance | Quarantine the lease, check GitHub state, and remove stale registration before replacing idle capacity. Never resend an ambiguous credential. |
| Node sleeps during execution | Stop offering capacity. Check the deadline on wake and tear down expired runners. Use GitHub's outcome and let the owner decide whether to rerun. |
| Cancellation | Let GitHub signal the runner. Reclaim canceled runners and confirmed idle surplus. Never replay steps automatically. |
| Server restart or duplicate message | Restore sessions, compare GitHub state with agents and leases, and retry idempotent commands. Reject stale generations. |
| Revocation or app removal | Block new work, request teardown, invalidate access, and reconcile runners where permissions allow. Flag unresolved exposure. |

## 8. Server, data, and protocol

**Web app.** Manage installations, architectures, account budgets, and
concurrency limits. Show node health, runtime, benchmark validity, active
leases, target and actual pool sizes, queue reasons, and links to GitHub logs. Explain each transfer's
duration, speed factor, historical estimate, confidence, and released hold.
Operators can drain nodes, revoke access, and investigate orphaned runners.
Audit config changes and credit adjustments.

**GitHub boundary.** For the repository pilot, validate the
[runner management permissions](https://docs.github.com/en/actions/how-tos/manage-runners/use-actions-runner-controller/authenticate-to-the-api)
with a test installation. Request repository Administration read/write for
runner registration, Metadata read, and Actions read for job events. Disclose
the broad Administration grant at setup. Scope installations to selected
repositories. Keep the App signing key in a managed key store. Consider
organization runner groups with [workflow restrictions](https://docs.github.com/en/actions/how-tos/manage-runners/self-hosted-runners/manage-access)
when onboarding larger teams.

`POST /github/webhooks` verifies the raw body with HMAC-SHA256, deduplicates
by `X-GitHub-Delivery`, and durably records the needed fields before a fast
2xx response. Process installation changes and job status asynchronously.
Follow [GitHub's delivery guidance](https://docs.github.com/en/webhooks/using-webhooks/best-practices-for-using-webhooks)
and periodically reconcile missed events. A late queued event cannot reopen
a completed job attempt.

**Agent boundary.** Pair the agent once via `POST /v1/devices/enroll`.
Use its revocable token to authenticate the outbound WebSocket over TLS
at `/v1/agent`. Version the message schema and
include command ID, lease ID, generation, and deadline on lease commands.
Report preparing, ready, claimed, and retiring counts by architecture and
template revision in heartbeats. On reconnect, reconcile the VM journal
and live runners before accepting offers. Support a small
command set for offers, launch, drain, and teardown. Never accept arbitrary
host shell commands. Persist command intent without credential payloads.

| PostgreSQL records | Invariant |
| --- | --- |
| Installations, repositories, scale sets | One scale set per repository and enabled architecture. Record the installation and funding account. |
| Benchmark runs, reference suites | Bind each result to a device, runtime configuration, concurrency, suite version, and expiry. |
| Pricing policies, workload history, lease quotes | Preserve the policy version and inputs used for settlement. Exclude the current attempt from its own history. |
| Accounts, holds, ledger entries | Available balances cannot go negative. Enforce balanced postings and unique settlement keys. |
| Devices, sessions, slots | Only the latest authenticated session may accept new work. |
| Leases, VM instances, runner identities | One active lease per slot. Record node, generation, unique instance and runner names, driver, template revision, and cleanup status. |
| Job attempts | Key by repository, run ID, attempt, and GitHub job ID. Link to a runner only after assignment. |
| Webhook receipts, outbox, audit events | Deduplicate delivery and command IDs. Commit reservations and outbound intent together. |

The normal lease lifecycle is
`reserved → offered → claimed → ready → registered → busy → cleaning → closed`.
The agent may still be booting the claimed VM. Lease readiness means the
agent has confirmed the guest is healthy for this particular lease.
Failed or expired leases enter cleanup or quarantine.
Serialize reservations with row locks and uniqueness constraints.
An agent renews a lease only for the current generation and within its hard
deadline. Stop issuing work on leadership loss. Expiration triggers
reconciliation before reuse of an uncertain slot.

## 9. Multipass VM lifecycle and Docker builds

### Why Multipass

One CLI covers all three host operating systems. This lets Forge maintain
one Rust adapter and one Ubuntu provisioning recipe. A full guest gives
each job its own kernel, filesystem, package manager, network, and Docker
daemon. The trade-offs are VM startup latency, host disk use, and a local
daemon that must stay available.

Target [Multipass 1.17.2](https://github.com/canonical/multipass/releases/tag/v1.17.2)
for the first compatibility test. Pin the tested client and daemon versions.
The following choices follow Canonical's [installation requirements](https://canonical.com/multipass/docs/latest/how-to-guides/install-multipass/)
and [driver settings](https://canonical.com/multipass/docs/latest/reference/settings/local-driver/).

| Host | First driver to test | Requirements and limits |
| --- | --- | --- |
| Linux | QEMU with KVM | Enable CPU virtualization and verify KVM access. Canonical distributes Multipass via snap. |
| macOS 14+ | QEMU using Apple's Hypervisor framework | Use an ARM64 guest on Apple Silicon and x64 on Intel. Evaluate the preview `applevz` driver separately. |
| Windows 10/11 x64 | Host Compute System (`hcs`) | Enable Virtual Machine Platform. [Multipass 1.17](https://github.com/canonical/multipass/releases/tag/v1.17.0) supports Home as well as Pro and Enterprise. The older `hyperv` driver is deprecated. |

Keep the host's existing driver setting. Run the agent under an account
authorized to use the local daemon. Report incompatible versions or drivers
in `forge doctor` and require explicit operator action to change them.
Verify the guest's architecture inside Ubuntu before publishing capacity.
Test Windows on ARM separately before claiming support.

### Prepare once per node

1. Use [cloud-init at launch](https://canonical.com/multipass/docs/latest/reference/command-line-interface/launch/)
   to provision Ubuntu 24.04 LTS with the architecture-matched Actions runner,
   a non-root runner account, Git, common development tools, Docker Engine,
   Buildx, Compose, and a Forge startup script. Keep the runner unregistered.
2. Check tool versions, guest free space, and Docker access as the runner
   user. Make provisioning idempotent and ensure each clone gets unique
   machine and SSH host identities. Never bake credentials, customer
   workspaces, runner registrations, or host mounts into the template.
3. Stop and retain a versioned template on the node. Only a stopped
   instance can be [cloned](https://canonical.com/multipass/docs/latest/reference/command-line-interface/clone/).
   Rebuild from the recipe when versions change. Test a new revision before
   switching new leases to it. Keep existing jobs on their original revision.

The proposed initial VM has 2 vCPUs, 4 GiB RAM, and a 40 GiB total virtual
disk. Require 20 GiB free for job data after provisioning. Reserve space for
the template, each clone, and disk growth under the contributor's limit.
Budgeting the full 40 GiB per disk, one template and two clones consume
120 GiB of the example's 140 GiB allowance. Verify actual guest sizes and
host free space before advertising a slot.

### Warm pool policy

Each Rust agent maintains a local pool of **booted, unused VMs**. They
have passed readiness checks but have no GitHub registration, JIT material,
repository assignment, or credit hold. The server schedules leases. The
agent owns VM inventory and serializes claims and replenishment.

- **Size.** Start with `--warm-vms 1` per active node. Treat this as a
  target for standby VMs within `--max-jobs`, CPU, memory, and disk limits.
  Match the guest architecture, template revision, and resource allocation.
- **Prepare.** Record a unique instance name in the local journal before
  cloning. Boot in the background and mark ready after cloud-init, runner,
  Docker, disk, and network checks pass. Start with one concurrent refill
  per node. Prioritize pending job offers over speculative work.
- **Claim.** Atomically change one unclaimed VM to claimed and persist its
  lease ID and generation before acknowledging. Repeated offers for the
  same lease return the existing binding. Reject stale generations. No
  claimed VM ever transitions back to standby.
- **Replenish.** Recalculate after a claim, cleanup, capacity change, or
  reconnect. Count in-progress refills toward the target. Pause replenishment
  during drain, disconnection, or resource pressure. Resume after reconciling
  inventory. Retire unhealthy and outdated standby VMs when templates roll.
- **Account.** Count each preparing, ready, claimed, or retiring VM exactly
  once against physical limits. A ready VM is an available slot, not an
  additional slot. Freeing a slot requires confirmed VM deletion.

For a fixed VM size, derive `capacity` from the minimum of the job limit
and the total slots that fit within each resource budget after overhead.
Include already allocated slots in this total. At each reconciliation,
count claimed VMs through job completion, then move them to retiring.

```text
vacant = max(0, capacity − preparing − ready − claimed − retiring)
refill = min(vacant, max(0, warm_target − ready − preparing))
```

Advertise ready slots and uncommitted vacant slots separately. A preparing
VM can be claimed while booting. Move it from preparing to claimed in
one operation and wait for its health checks before registration.
Reconcile outstanding offers before advertising new capacity. If resources
shrink, stop accepting new jobs and retire excess idle clones first.

### Agent commands

The [Phase B qualification guide](images/ubuntu/README.md) covers the
versioned cloud-init recipe and current opt-in CLI. The following commands
illustrate the underlying lifecycle on ARM64. In the agent, pass arguments
directly to the executable, use JSON for state, and impose a deadline on
each command.

```sh
# Check the local service and prepare a template once.
multipass wait-ready --timeout 30
multipass version --format json
multipass get local.driver
multipass launch 24.04 --name forge-base-arm64-v1 --cpus 2 --memory 4G --disk 40G --cloud-init runner.yaml --timeout 900
multipass exec --no-map-working-directory forge-base-arm64-v1 -- sudo -u runner docker info
multipass stop forge-base-arm64-v1

# Prepare one unused VM before a lease exists.
multipass clone forge-base-arm64-v1 --name forge-vm-a123
multipass start forge-vm-a123 --timeout 90
multipass info forge-vm-a123 --format json
multipass exec --no-map-working-directory forge-vm-a123 -- cloud-init status --wait
multipass exec --no-map-working-directory forge-vm-a123 -- uname -m
multipass exec --no-map-working-directory forge-vm-a123 -- sudo -u runner docker info
```

`wait-ready` checks the daemon. The guest readiness check must also confirm
the runner binary, workspace, DNS, clock, and network access. A healthy
standby VM waits here. Only after claim and lease validation, request JIT
configuration, transfer it once to a temporary, access-restricted
file inside the clone, and start the runner through the guest bootstrap.
Use [Multipass transfer](https://canonical.com/multipass/docs/latest/reference/command-line-interface/transfer/)
with standard input so no secret appears in host command arguments or the
template. The bootstrap consumes the file and removes it. Monitor the guest
and GitHub separately. An interrupted CLI connection does not establish
that the workflow exited.

### Cleanup and recovery

On restart, compare the journal of standby and leased VMs with
`multipass list --format json` and server leases. Never infer ownership from
a name prefix alone. Exclude templates and unrelated user instances. Recheck
health before restoring a known unused VM to the pool. Quarantine uncertain
instances until reconciled. Destroy any Forge clone whose unused status
cannot be established once an active assignment has been ruled out.

For a confirmed finished or expired lease, stop only its VM, then use
[`multipass delete --purge <name>` in 1.17.2](https://github.com/canonical/multipass/blob/v1.17.2/docs/reference/command-line-interface/delete.md).
Verify absence before returning the slot. Avoid global cleanup commands.
Check `multipass help delete` during qualification because the
[rolling documentation](https://canonical.com/multipass/docs/latest/reference/command-line-interface/delete/)
describes different deletion semantics. Block untested cleanup behavior.

The 1.17.2 source includes clone implementations for
[QEMU](https://github.com/canonical/multipass/blob/v1.17.2/src/platform/backends/qemu/qemu_virtual_machine_factory.cpp#L178),
[HCS](https://github.com/canonical/multipass/blob/v1.17.2/src/platform/backends/hcs/hcs_virtual_machine_factory.cpp#L210),
and [AppleVZ](https://github.com/canonical/multipass/blob/v1.17.2/src/platform/backends/applevz/applevz_virtual_machine_factory.cpp#L94).
Clones inherit template configuration and data. The API makes no assumption
about instant copy-on-write cloning. Benchmark disk growth and concurrent
startup on each driver. If cloning fails qualification, test a clean launch
with cloud-init as a slower way to populate the same pool.

### Docker workflows

Install [Docker Engine for Ubuntu](https://docs.docker.com/engine/install/ubuntu/)
inside the guest. Ordinary shell steps run in the VM. GitHub's
[container actions and service containers](https://docs.github.com/en/actions/reference/runners/self-hosted-runners)
use its local daemon, as do Compose and Docker builds. The host Docker
socket stays outside the guest. Deleting the VM clears local layers,
volumes, and the workspace together.

### What BuildKit does

[BuildKit](https://docs.docker.com/build/buildkit/) builds images when a
workflow runs `docker build` or `docker buildx build`. It can run independent
Dockerfile stages in parallel, skip unused stages, and reuse cached layers.
For example, copying the dependency manifest before application source lets
a source-only edit reuse the dependency installation layer.

Use the builder included with Docker Engine. Jobs that only run tests or
start existing images need no build service. Local build caches disappear
with disposable engines. To share layers across runs or machines, opt into
a [repository-scoped external cache](https://docs.docker.com/build/cache/optimize/)
using `--cache-from` and `--cache-to` on a compatible builder. Measure cold
and warm builds before adopting a shared cache.

### Operations

- Version the Ubuntu provisioning recipe, guest bootstrap, and CLI together.
  Track [runner update deadlines](https://docs.github.com/en/actions/reference/runners/self-hosted-runners)
  and critical patches. Test a new digest on a small group of devices before rollout.
  Block revoked versions and support rollback to a supported image.
- Deploy the Go server behind TLS with managed PostgreSQL, backups, and
  private storage for signed images and restricted diagnostics. Keep job
  logs in GitHub. Forward redacted runner diagnostics before runner cleanup
  with short retention. Exclude tokens, JIT material, and repository contents
  from telemetry.
- Use Prometheus for queue age, dominant shares, startup latency,
  interruptions, stale leases, credit settlement lag, and cleanup failures.
  Track warm claims, on-demand starts, refill failures, time to replenish,
  idle RAM, disk usage, and lease-to-runner latency by startup path.
  Track benchmark drift, estimate error, and cost differences for
  comparable builds across hardware classes.
  Trace scheduling through settlement with OpenTelemetry. Alert on ledger
  imbalance, orphaned runners, and stuck holds.

## 10. Infrastructure roadmap

Start with the Go server, PostgreSQL, Rust agents, Multipass, and the
observability stack. Install Docker and BuildKit in each Ubuntu template.
Scale stateless API replicas and connection gateways horizontally
while keeping one logical allocator. Add each component when its operational
benefit justifies the additional failure modes.

| Later addition | Trigger | Responsibility and boundary |
| --- | --- | --- |
| [Firecracker](https://github.com/firecracker-microvm/firecracker/blob/main/docs/getting-started.md) | Linux clone or startup costs remain high after template tuning | Compare a KVM microVM against Multipass on the same host. Adopt only if it improves measured throughput and passes the same workflow and cleanup tests. |
| Redis | Frequent presence reads or rate-limit updates overload PostgreSQL | Cache device presence with expiry and coordinate rate limits. Rebuild from agents and keep reservations and balances in PostgreSQL. |
| Kafka | Multiple consumers need independent replay or outbox delivery falls behind | Stream committed events from the outbox to analytics and notifications. Partition by entity ID and deduplicate on consumption. |
| Kubernetes | API, gateway, and worker replicas need independent rollout and autoscaling | Orchestrate Forge's control plane. Runner nodes stay outside the cluster. |
| etcd | Scheduler partitions need independent leader election beyond PostgreSQL locks | Move ownership leases to a dedicated coordination cluster. Use one election authority per partition and fence stale writers at the database. Keep the credit ledger in PostgreSQL. |
| NATS JetStream | Durable command routing across gateways outgrows the outbox workers | Evaluate against the existing messaging stack before adding another broker. |
| Phi accrual failure detector | Fixed heartbeat thresholds cause false alarms on variable connections | Adapt suspicion to observed heartbeat intervals while retaining hard lease deadlines. |

If the allocator is partitioned later, assign each device to exactly one
partition and coordinate global repository shares and account budgets.
Independent local DRF decisions alone cannot guarantee global fairness.

## 11. Proposed monorepo

```text
forge/
├── PROJECT.md
├── server/                  # Go module
│   ├── cmd/forge-server/    # HTTP server and worker entry point
│   ├── internal/
│   │   ├── github/          # App, scale set adapter, webhooks
│   │   ├── scheduler/       # DRF, device scoring, leases, reconciliation
│   │   ├── pricing/         # Benchmark calibration, workload estimates, quotes
│   │   ├── credits/         # Holds, ledger, settlement
│   │   ├── devices/         # Enrollment and agent sessions
│   │   ├── web/             # Dashboard, access control, API
│   │   └── store/           # PostgreSQL queries and transactions
│   └── migrations/
├── cli/                     # Rust workspace
│   └── crates/
│       ├── forge/           # Commands and configuration
│       ├── agent/           # Supervisor, warm pool, claims, watchdog
│       ├── benchmark/       # Runner benchmark execution and reporting
│       └── runtime/         # VM lifecycle and local lease journal
│           └── multipass/   # CLI adapter, JSON inventory, cleanup
├── protocol/                # Versioned schemas and Go/Rust test fixtures
├── images/
│   └── ubuntu/              # runner.yaml, guest bootstrap, tool manifests
├── deploy/                  # Local PostgreSQL and deployment configuration
└── tests/e2e/               # Fake devices and GitHub integration scenarios
```

Keep both languages independently buildable. Test protocol compatibility in
CI with shared fixtures. Exercise each supported driver with the same suite.

## 12. Delivery plan and decisions to validate

| Phase | Demonstration required to proceed |
| --- | --- |
| 0 · VM lifecycle | On macOS, Windows, and Linux, provision a template and start two independent clones where resources permit. Check guest architecture, free space, CPU, memory, networking, unique machine identities, and deletion of only the leased instances. |
| 0a · Warm pool | Test targets of zero, one, and above capacity. Race two offers for one VM, replay an offer, cancel during refill, pause, restart the agent, and rotate templates. Verify single use, no pre-registration, no idle credits, and no excess allocations. |
| 1 · GitHub integration | Register each architecture's scale set. Run an existing workflow by changing only `runs-on`. Check JIT registration, shell steps, cancellation, deregistration, and complete VM cleanup. |
| 2 · Docker compatibility | Test image builds, Compose, job containers, container actions, and a PostgreSQL service. Confirm a file, container, and volume created in one job are absent from the next. |
| 3 · Scheduling and recovery | Verify DRF, weighted placement, duplicate events, node sleep, loss of connectivity, emergency stop, and leader failover. No double booking or automatic job replay. |
| 4 · Credit accounting | Test concurrent holds, self-funded jobs, refunds, historical estimates, speed calibration, and idempotent settlement. |
| 5 · Network rollout | Connect the remaining machines, check dashboard visibility, and compare cold and warm Docker builds before enabling any external cache. |

### Decisions to validate

1. Which host and driver combinations pass the suite? Record failures under
   VPNs, sleep, CLI timeouts, daemon restarts, and agent crashes. Require
   successful cleanup before advertising a host.
2. Measure median and p95 time from lease acceptance to runner readiness,
   disk growth, and memory overhead for on-demand clones and warm claims.
   Compare the default target of one with zero and two under bursts.
3. How do scoring weights affect interrupted jobs, queue times, and node
   utilization? Calibrate credit limits and history confidence on real builds.
4. Check [GitHub's Actions terms](https://docs.github.com/en/site-policy/github-terms/github-terms-for-additional-products-and-features#actions)
   when expanding to additional repositories.
