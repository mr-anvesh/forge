# Network scheduling and recovery

Phase G is opt-in. The automated tests use PostgreSQL and simulated GitHub
and VM operations. Qualify the [single-slot pilot](pilot.md) first. Use
disposable private repositories with trusted workflows and a trusted LAN.
All eligible contributors can execute jobs from any selected repository of
the matching architecture.

## Enable a test network

1. Configure [GitHub discovery](github-discovery.md), TLS and
   [device enrollment](agent.md). Enable the native labels in two test
   repositories. Copy the local **Set ID** values from `/github/`. Drain
   the pilot, including outstanding holds and runner cleanup.
2. Leave both pilot variables empty. Set `FORGE_NETWORK_SET_IDS=1,2` on
   the server, substituting your IDs. Keep `FORGE_OPERATOR_TOKEN` and the
   GitHub configuration. Start the server. Only listed sets can acquire or
   dispatch work. Other enabled sets remain in discovery.
3. In `/github/`, grant credits to the funding account and approve a
   benchmark, repository concurrency and cumulative budget for each
   participating repository. The first network report establishes the
   shared reference. A device approval binds it to that funding account.
   A job reserves ten credits for up to ten billable minutes. The account
   concurrency limit defaults to 32 across its repositories. Repository
   limits apply across both labels. Existing valid calibrations and budgets
   are retained during migration.
4. Start two qualified hosts with separate credentials and state directories.
   For each host, a one-slot test uses the following command.

   ```sh
   forge contribute --live --allow-jobs --cpu 2 --memory 5GiB --disk 80GiB \
     --max-jobs 1 --warm-vms 1
   ```

   Use `forge benchmark --live` for this size. The current CLI benchmark
   measures one guest. For two through eight slots the server requires a
   genuine report measured under that concurrency. Never relabel an
   isolated measurement. The eight-slot execution limit leaves room for
   the offer list and a launch in the 16 KiB protocol frame. Oversized
   replies fail closed.

## Allocation

The allocator reads a repeatable PostgreSQL snapshot for each decision.
The denominator includes occupied and idle schedulable slots across both
architectures. Each slot accounts for two CPUs, 4,608 MiB including
overhead, and 40 GiB of writable storage. The stopped template consumes
additional disk. A live lease counts once through physical removal.
An unclaimed standby has no repository share.

The lowest dominant resource share wins among feasible requests, then
oldest demand, repository ID and set ID. Placement combines observed
reliability (35%), residual fit (25%), warm readiness (20%), network
performance (10%) and service relative to offered slot time over the last
hour (10%). An unknown reliability or network score starts at 0.5. The
server measures the assignment-to-heartbeat round trip and blends in
observed runner startup time. The least recently assigned device wins
a score tie, then device ID and slot number.

The server admits one cold start per device at a time. Ready guests can
still be claimed. The agent serializes VM operations and handles one JIT
payload per reply. An unhealthy or stale node receives no new reservations.
The server retries reservation conflicts twice with jitter, limits each
pass to 32 commits and rechecks on heartbeats, listener events and a
five-second timer. GitHub retry guidance delays further API work.

`TotalAssignedJobs` already includes running jobs. A pending acquisition
does not increase the target. The listener can request one extra discovery
hint when feasible. Acquisition requires a committed lease and hold. A
lost response stays pending until further evidence or expiry. An uncovered
assignment can receive a funded replacement without another acquisition.
Such a lease has a null request ID. GitHub still chooses the actual job.
Settlement requires the confirmed runner and REST attempt.

## Operations and recovery

Migration 007 preserves the Phase F outbox, quotes and holds. Use one
server and direct PostgreSQL connections. Reserve one connection for the
allocator and one per enabled scale-set listener in addition to the normal
pool. Transaction-pooling proxies cannot own these session locks. A new
owner increments the durable epoch. A standby rejects inventory exchanges
until elected so a missing owner cannot send an empty cancellation list.
Existing launches keep their command ID, slot generation and deadline.
An ambiguous launch requires cleanup and registration reconciliation.
A missing heartbeat alone never proves a VM was removed.

Inspect wait reasons and UTC queue age on `/github/`. The following query
shows the inputs to recent decisions, the selected slot and lifecycle.

```sql
SELECT l.reserved_at, l.repository_id, l.set_id, l.request_id, l.device_id,
       l.slot, l.generation, l.leader_epoch, l.placement, p.authorized_at,
       p.offered_at, p.started_at, l.removed_at, p.retired_at, t.kind, t.amount
FROM leases l JOIN pilot_runs p ON p.lease_id=l.id
LEFT JOIN ledger_transactions t ON t.lease_id=l.id
WHERE p.network ORDER BY l.reserved_at DESC LIMIT 50;
```

Pause the agents before changing scope. Let running jobs complete and
keep the same settings through cleanup and settlement. Verify there are
no open holds or unretired runs, then unset `FORGE_NETWORK_SET_IDS` and
restart to return to discovery.

## Verification

Use the disposable test database in the [verification guide](../README.md#verification).

```sh
(cd server && go test -race -count=1 ./internal/scheduler ./internal/github -run 'TestNetwork|TestDominant|TestPlacement|TestConcurrent')
(cd cli && cargo test --workspace --locked --offline)
```

For live qualification, run competing matrices in two repositories,
disconnect one host during a job, restart the server and restore the
host. Check the query above against GitHub attempts and agent inventories.
Require one launch per lease, no overlapping leases on a slot, no duplicate
charges and no automatic job replay. Compare cold startup p95 against the
provisional 90-second startup allowance. Live evidence remains pending.
