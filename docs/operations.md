# Forge operator guide

Sign in at `/github/` using the [configured GitHub operator](github-discovery.md).
The browser session lasts 30 minutes and expires on server restart. The
dashboard uses the same origin and requires cookies. Keep TLS enabled on
the LAN. Pair devices separately at `/devices` with the operator token.

## Dashboard

| Page | What to check |
| --- | --- |
| `/repositories` | Select an installed repository and architecture. Enabling a label creates a remote scale set. Set the funding account, concurrent jobs, cumulative credit budget, runtime, rate cap and reconciliation period. Review the maximum hold and copy the YAML. |
| `/nodes` | Check session, heartbeat, template, driver, capacity, ready target, benchmark expiry, cleanup and current leases. Drain, resume or revoke a machine. |
| `/jobs` | Compare queued, assigned, running and live lease counts. Open a job in GitHub for workflow logs. Select a lease to inspect timing, the startup path and ranking. |
| `/leases/{id}` | Review the exact inputs, debit and unused hold. Successful linked jobs with a workflow, expanded job name and commit can seed a versioned reference trace. |
| `/accounts/{id}/ledger` | View the latest 200 holds and transfers, including releases and corrections. Grants require whole credits and an audit reason. A retry with the same operation UUID is idempotent. |

The server verifies the repository ID, installation and name against the
user's current GitHub access. Repository changes require GitHub admin access
and local funding-account administration. Switching accounts requires both
accounts' approval rights and no active lease or unresolved hold. Spending
follows the repository. The single-slot pilot keeps its funding account and
concurrency fixed while active. Settings affect future reservations. The account
and node pages use local account administration, allowing operators to
drain machines during GitHub outages. The configured operator can manage
unlinked devices.

A drain blocks new reservations immediately. On the next successful sync
the agent retires standby VMs and keeps existing running work subject to
deadlines. A local pause persists independently. Revocation invalidates the
token and requires re-enrollment. If a disconnected host is accessible,
use `forge stop` there to request immediate cleanup.

`audit_events` records membership, budget, repository, device and grant or
reversal changes. Actor values distinguish GitHub IDs, internal user IDs,
pairing operations and direct database sessions. Restrict database and
backup access. Avoid secrets in audit reasons and trace labels.

## Metrics and traces

Set `FORGE_METRICS_TOKEN` to a separate random secret of at least 24
characters and restart. Configure the Prometheus scrape target with HTTPS,
path `/metrics` and bearer authorization. The endpoint is absent when the
token is unset. Neither device credentials nor operator sessions can scrape
it. Metrics are aggregated across the server without per-job labels.

| Metric suffix after `forge_` | Interpretation |
| --- | --- |
| `queue_age_seconds` | Oldest outstanding scale-set wait. Check the Jobs page for its reason. |
| `warm_hits_total`, `on_demand_starts_total` | Claimed slots that were ready or vacant at reservation. A preparing guest has its own path and contributes to neither count. |
| `refill_seconds_sum`, `refill_seconds_count` | Observed time below the attainable standby target, ending on a matching heartbeat. Divide changes in the sum by changes in the count. Pauses and stale sessions interrupt measurement. |
| `vm_memory_growth_bytes`, `vm_disk_growth_bytes`, `vm_samples` | Positive growth since each current guest's first successful Multipass sample in this supervisor process. A zero sample count means no measurement. |
| `cold_start_p95_seconds` | Reservation to reported runner startup over the last 24 hours. Includes coordination time. |
| `interruption_ratio` | Confirmed host failures divided by host failures plus settled executions over 24 hours. A failing test is an execution. |
| `quarantined_slots`, `orphan_runners` | Quarantined slots on fresh devices and suspected stale or ambiguous registrations requiring investigation. |
| `settlement_lag_seconds`, `overdue_holds` | Maximum completion-to-settlement lag for usage posted in 24 hours, and unresolved holds past deadline. |
| `ledger_balance_microcredits` | Net sum of all postings. Alert on any nonzero value. |

For optional OpenTelemetry export, set `OTEL_EXPORTER_OTLP_TRACES_ENDPOINT`
to a trusted OTLP/HTTP trace endpoint including its path. Leave it unset to
disable export. The server reconstructs a `forge.lease` span from persisted
timestamps after usage or unknown-outcome settlement, including events from
before a restart. Correlate `lease.id`, `command.id` and `runner.id` with
structured launch and settlement logs. Configure short retention on the
collector. The agent sends only fixed failure codes. The latest code per
device is visible for 15 minutes and swept every minute while the registry
is running. Workflow logs stay in GitHub. Keep credentials, JIT material
and repository contents out of diagnostics.

## Incident procedures

### Stalled queue

Start with the oldest wait at `/jobs`. Check the exact architecture and
installation, last poll, server execution allowlist, and whether GitHub is
throttling requests. Assigned includes running jobs. Check available
credits and remaining budget against one full hold, then repository and
account concurrency. On Machines check that the device is online, opted
into jobs, calibrated for its current concurrency and accepting work.
A standby contributes capacity only after a claim. Never change a job's
architecture to force placement.

### Multipass unavailable

Drain the machine. Run `forge status`, `forge doctor` and `multipass list`
on the host. Verify daemon health, disk headroom, power policy and driver.
Compare journal names with the daemon before restarting the supervisor.
Follow [agent recovery](agent.md#control-and-recover) for quarantined pool
VMs. Never purge unrelated instances. Resume after a healthy inventory.

### Stuck registration

Find the command ID and unique runner name in the lease. Check the matching
set and runner ID in GitHub, the agent claim and the registration deadline.
A missing JIT response is ambiguous. Never resend it. Let the reconciler
withdraw the offer and verify absence on a later inventory. Investigate
permission loss if retirement stalls. Remove a leftover registration only
after confirming its identity, VM removal and absence of active work.

### Unlinked job

Open the GitHub attempt from Jobs. Verify run ID, attempt number, REST job
ID, repository, architecture and runner name and ID against the lease.
Allow the next REST scan to repair delayed events. Check installation access
and API throttling. A scale-set request ID cannot substitute for a REST job
ID. Do not rerun automatically or settle from a display name. Unknown
outcomes release at zero after the frozen deadline.

### Disputed charge

Open the ledger entry and [replay the calculation](credits.md#hybrid-pricing).
Compare confirmed timestamps, authorization caps, reference trace, sample
count and confidence. Check for a pre-existing reversal. For a confirmed
error, an administrator of both affected accounts can use the existing
Go accounting service `credits.Reverse` with the original transaction UUID,
internal administrator ID and reason. The service verifies available funds
and records a compensating transfer. Never edit a hold or a posted debit.

### Image rollback

Drain the affected devices and wait for active jobs and cleanup. Stop the
supervisors. Select the previous supported CLI and matching qualified
stopped template for the same native architecture and driver. If necessary
repeat [VM qualification](../images/ubuntu/README.md) before use. Re-run
the benchmark, approve a matching calibration and start one canary. Verify
a clean clone, Docker, teardown and refill before resuming the rest.

### PostgreSQL backup and restore

For a planned cutover, drain hosts, finish reconciliation and stop the
server. Use a restricted directory and encrypt the backup at rest. Restore
into an empty, isolated database. Set `FORGE_RESTORE_URL` to that separate
target. Keep restored services disconnected from GitHub and devices during
verification.

```sh
umask 077
pg_dump --format=custom --exclude-table-data=runner_diagnostics \
  --file=forge.dump "$FORGE_DATABASE_URL"
pg_restore --exit-on-error --single-transaction --no-owner --no-privileges \
  --dbname="$FORGE_RESTORE_URL" forge.dump
FORGE_DATABASE_URL="$FORGE_RESTORE_URL" ./server/forge-server migrate
psql "$FORGE_RESTORE_URL" -c 'SELECT coalesce(sum(delta),0) FROM postings'
psql "$FORGE_RESTORE_URL" -c 'SELECT id,balance,held FROM account_balances ORDER BY id'
psql "$FORGE_RESTORE_URL" -c 'SELECT id,device_id,slot,runner_name FROM leases WHERE removed_at IS NULL'
```

Compare balances, grants and unresolved holds against the source. Require
zero net postings. For disaster recovery, reconcile every possible live VM
and GitHub runner created since the backup before enabling execution.
Rotate credentials revoked since the backup. Ensure the original server is
offline, start a single restored server with the same execution scope and
confirm fresh sessions and monotonically increasing epochs before resuming.
