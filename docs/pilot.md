# Single-slot runner pilot

Phase F is experimental. The offline tests use a real PostgreSQL database,
the GitHub SDK listener and the Rust supervisor with simulated GitHub and
Multipass. Live GitHub registration, LAN TLS connectivity, guest isolation
and both native architectures still need qualification.

Use one server and one private, disposable repository with trusted workflows.
Any compatible job on the selected scale set can use the runner. Review
queued work before enabling it. Keep the host, server and guests on a
trusted network. The runner user has guest Docker access.

## Enable one test machine

1. Follow [GitHub setup](github-discovery.md) and [device pairing](agent.md).
   For LAN use, bind `FORGE_ADDR` to the LAN interface, configure
   `FORGE_TLS_CERT` and `FORGE_TLS_KEY`, and use the same trusted HTTPS
   origin for `FORGE_BASE_URL`, `FORGE_SERVER_URL` and the GitHub callback
   origin. Test `/readyz` from the contributing host. Leave webhooks disabled.
2. Enable one native scale set. Copy its **Set ID** from `/github/` and the
   device ID printed at pairing. In the server environment set
   `FORGE_PILOT_SET_ID` to the local numeric ID and `FORGE_PILOT_DEVICE_ID`
   to the enrolled ID. Keep the operator token and GitHub settings. Restart
   the server. Other scale sets stay in discovery mode.
3. [Qualify a clone template](../images/ubuntu/README.md) on the host.
   Run `forge benchmark --live` and review the complete JSON report.
   In `/github/`, grant the funding account 30 whole credits with an audit
   reason. Paste the report and approve a 30-credit cumulative test budget.
   Reload the page to verify balances and calibration. A form retry uses
   the same grant UUID. A fresh form creates a new grant.
4. Start the foreground supervisor on the paired host.

```sh
forge contribute --live --allow-jobs --cpu 2 --memory 5GiB --disk 80GiB \
  --max-jobs 1 --warm-vms 1
```

Allow 40 GiB more per additional retained template. Verify `forge status`
shows one ready guest and `allow_jobs` is true. Without the flag, a normal
pool continues to manage standby VMs only. The pilot accepts zero or one
standby and exactly one job slot.

The pilot links the device to the funding account and uses the approved
machine as its own 1.0 reference for 30 days from measurement. Approval
sets a 600-second billing limit and a cap of one credit per minute. The
10-credit hold must fit both the available balance and remaining repository
budget. Self-funding consumes the budget and records gross spending and
earnings. The separate hard deadline includes provisioning time. Use a
10-minute workflow timeout.

## Verify the live path

Use the [smoke workflow](../IMPLEMENTATION_PLAN.md#f--first-real-job) in the
test repository. Dispatch it twice sequentially, checking for a fresh
checkout, no previous marker or Docker volume, and a different VM and
runner each time. Wait for a replacement ready guest. Stop the supervisor
with `forge stop`, wait for cleanup, and repeat with `--warm-vms 0`. A cold
pool should return to vacant. Repeat on a qualified x64 host with the
matching label and architecture assertion. Test cancellation and a compatible
existing workflow with only its label changed.

Record the following timeline with the observed queue and refill times,
using a private test database. Redact identifiers before sharing it.
Compare each charge with the GitHub attempt's timestamps. REST scans run
about once a minute and may settle after physical cleanup.

```sql
SELECT l.id, l.request_id, l.reserved_at, p.offered_at, p.vm, p.claimed_at,
       p.launch_intent_at, p.delivery_at, p.runner_id, p.started_at,
       g.run_id, g.updated_at AS request_updated, t.attempt, t.job_id,
       t.completed_at, t.kind, t.amount, t.created_at AS resolved_at,
       p.withdrawn_at, l.removed_at, p.retired_at
FROM pilot_runs p JOIN leases l ON l.id = p.lease_id
LEFT JOIN github_requests g ON g.set_id = l.set_id
  AND g.runner_name = l.runner_name AND g.runner_id = p.runner_id
LEFT JOIN ledger_transactions t ON t.lease_id = l.id
ORDER BY l.reserved_at;
```

## Recovery and shutdown

Migration 006 adds a single active pilot record and preserves existing
leases. The server stores a repeatable offer and a unique launch intent.
Only a matching claimed, checked VM can receive one in-memory JIT payload.
The bootstrap reads stdin into a private guest file, removes it and starts
the official listener as the runner user. It passes the value through
`ACTIONS_RUNNER_INPUT_JITCONFIG` inside the guest. The pinned runner
[consumes and removes input variables](https://github.com/actions/runner/blob/v2.339.0/src/Runner.Listener/CommandSettings.cs#L101-L129)
and [classifies JIT configuration as a secret](https://github.com/actions/runner/blob/v2.339.0/src/Runner.Common/Constants.cs#L98-L109).
The agent journals launch state
without the credential. It retires an interrupted launch and probes a
running guest after restart.

A failed or missing JIT response blocks another launch. The server withdraws
the offer after the uncertainty window, waits for a later inventory proving
absence and checks GitHub by unique runner name and set before removing a
stale registration. Never manually reuse the VM. A revoked or permanently
offline node may require operator reconciliation. A process exit alone
cannot authorize settlement. Without conclusive GitHub evidence, the hold
remains pending until the reconciliation deadline, then releases at zero.

To drain, run `forge pause`, let active jobs finish, verify there are no
open holds or pending removals, then run `forge stop`. Remove both pilot
settings together and restart the server to return to discovery. Keep the
same pilot settings during recovery until cleanup and settlement finish.

## Reproduce offline

Build both binaries and configure a disposable `FORGE_TEST_DATABASE_URL`
as in the [verification guide](../README.md#verification). On macOS or Linux
run the following from the repository root.

```sh
export FORGE_TEST_AGENT="$PWD/cli/target/debug/forge"
(cd server && go test -race -count=1 ./internal/github -run TestPilot)
(cd cli && cargo test --offline --workspace --locked)
ruby tests/e2e/ubuntu_recipe.rb
```

The supervisor test starts a loopback gateway, supplies a pre-existing
simulated VM, checks launch through stdin and verifies deletion on exit.
The pool tests exercise warm refill, cold startup, stale commands and
restart. The guest fixture uses a stub service manager and listener.
