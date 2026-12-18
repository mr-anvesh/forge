# Reservations and baseline credits

Phase E runs the accounting path against PostgreSQL with simulated GitHub
and device inputs. The [Phase F pilot](pilot.md) connects the same path to
runner delivery and settlement. An operator must approve a reference
machine, configure the budget and fund the account.

## Verify locally

Use a disposable PostgreSQL database as described in the
[verification guide](../README.md#verification). The database tests create
and drop private schemas. No GitHub installation or Multipass host is needed.

```sh
(cd server && go test -race -count=1 ./internal/pricing ./internal/github ./internal/devices)
```

Set `FORGE_TEST_DATABASE_URL` first. Otherwise the PostgreSQL cases skip.
[The integration tests](../server/internal/github/accounting_test.go) cover
competing requests, rollback, lost responses, stale candidates, refunds,
concurrent settlement, replay on a fresh connection pool and corrections.
The benchmark medians in these tests are synthetic.

## Before a reservation

Migration 005 preserves existing devices, sessions and budgets. Account
zero is reserved for issuance. Existing accounts start with zero balance.
The following inputs must be present for a funded reservation.

- A repository needs active installation access, a scale set, a funding
  account, concurrency limit and a budget. The budget sets a cumulative
  microcredit limit, maximum runtime in seconds and a speed cap in
  microcredits per minute. One credit is 1,000,000 microcredits.
- An administrator can issue an auditable grant with `credits.Grant`.
  Reuse the operation UUID on retry. The actor is the internal user ID.
- An enrolled device needs a linked contribution account and a current,
  approved calibration. The operator chooses reference medians for a
  pricing version and links the device to a calibration using that version.
  The pilot operator can approve a single reference machine at `/github/`.
  No agent may submit its own price.
- The latest inventory and heartbeat must agree on the session, driver and
  template. The heartbeat must follow the inventory and be at most 45
  seconds old. The pool must accept work and the numbered position must
  be ready and unclaimed or vacant. Quarantined inventory blocks allocation.

The [benchmark](agent.md) runs each component three times. Suite
`forge-linux-r2` replaces the previous JavaScript parsing task with a local
module bundling task. Discard r1 timings for pricing. The current probe
measures one qualified clone at 2 vCPUs, 4096 MiB RAM and 40 GiB disk.
It cannot qualify a two-job pool. Require a separate measurement under
matching concurrent load before approving a larger pool. Changing the
template, driver, architecture or configured concurrency requires a matching
calibration. Approval also has an explicit expiration.

The `measured-v1` model divides each reference median by the corresponding
device median. The weights are compilation 30%, JavaScript 20%, compression
15%, memory 15%, disk 10% and crypto 10%. The reference scores 1.0.
Integer ratios preserve exact intermediate values. Pricing versions and
calibrations are append-only. Each lease holds an immutable quote referencing
the calibration, along with the authorized runtime, rate cap and accounts.

## Transaction and recovery boundaries

1. A discovery poll can report demand without holding funds. The listener
   locks the scale set and request. The allocator checks the leader epoch,
   locks accounts in ID order, the repository and budget, then the device,
   session and slot. Under PostgreSQL READ COMMITTED it rereads spending
   after the locks. A unique index excludes a second live occupant.
2. The lease, generation, quote, hold and pending GitHub request commit
   together. The pending request is the durable acquisition intent. The
   hold rounds the maximum seconds times the cap divided by 60 upward to
   a microcredit. Both account and budget must cover it. The pilot allows
   one minute to offer, five more to start, two more to register, then the
   authorized runtime and one hour for reconciliation. These are provisional.
3. Before acquisition the adapter checks for a committed pending request
   with a live, funded lease and a current epoch. No row locks span the
   GitHub call. A definite decline before dispatch releases funds and the
   unused slot. A lost response retains the intent and hold for reconciliation.
   Never blindly repeat the acquisition.
4. `credits.Settle` matches the assigned runner name and numeric ID, set,
   repository, architecture and workflow run against a REST-confirmed job
   attempt. A webhook alone cannot authorize payment. Only the interval
   from GitHub start to finish counts. Round up to whole seconds, cap
   runtime and speed, then round to the nearest microcredit, halves up.
   A 150-second run at reference speed costs 2.5 credits and returns 7.5
   of a 10-credit hold. With self-funding the budget still consumes 2.5
   credits and the account records both gross amounts.
5. The reconciler can call `credits.Release` with confirmed no-start or
   host-failure evidence. An unknown outcome requires the reconciliation
   deadline to pass. These resolutions pay zero. Only call
   `scheduler.ConfirmRemoved` after verifying removal of the exact VM or
   establishing that no offer was sent. Funding and cleanup can finish
   in either order. Expiry alone never frees a physical slot.

One ledger transaction stores both sides. The `postings` view expands each
transfer into equal and opposite entries. A unique lease and a unique
repository/run/attempt/job key prevent duplicate payments. Use
`credits.Reverse` for a full compensating transfer. It requires admin rights
on affected user accounts and sufficient available funds. Gross totals retain
the original activity. Net balances and budget spending reflect corrections.

`forge credits` returns the linked account's available, held, pending,
gross earned and gross spent microcredits as decimal strings. Pending is
the maximum potential contribution from unresolved holds. An unlinked
device reports `"credits": null`. Itemized history is available internally
through `ledger_transactions`, `credit_holds` and `postings`.

## Hybrid pricing

Migration 008 preserves older measured quotes. Each new hold freezes
`hybrid-v1`, its calibration, caps and history cutoff. The reconciliation
window defaults to one hour after the hard deadline. Administrators can set
60 through 604800 seconds for subsequent holds on the Repositories page.

New workloads use the general suite. To classify recurring work, open a
successful linked lease and record an actual reference duration, component
and percentage of reference time, matrix variant and input/cache version.
A new trace creates a new history group. Use distinct expanded GitHub job
names for matrix variants. The server matches repository, workflow name,
exact head commit and expanded name. It declines ambiguous duplicate names
within an attempt. The environment must match reference version, native
architecture, driver, template, CPU, memory, disk and concurrency. GitHub
does not supply a general cache fingerprint. Record a fresh trace whenever
material inputs change, or keep variable work unclassified.

For component fraction `f` and fixed-work speedup `r`, adjusted speed is
`1 / (1 - f + f/r)`. The server records this estimate in shadow mode and
charges the capped general rate until validation. It considers up to 31
successful, unreversed prior runs completed and posted before the cutoff,
with one sample per workflow run. It excludes the current run and retries,
partial work, timeouts, cancellations and failures. History uses the median
of exact measured FCUs before blending. A failed test can still earn elapsed
credits. A confirmed host failure pays zero.

The initial validation policy needs at least three samples across two
devices. The median must fall within 10% of reference work, at least 75%
of samples within 20% of the median and current work within 50% of it.
Validated confidence is sample count divided by eight, capped at 0.75.
Otherwise the historical weight is zero. These thresholds are provisional.

To replay a debit, inspect **Exact inputs in microcredits** on the lease.
Multiply the applied rate by billable seconds divided by 60. Bound that
result and the historical median separately by the hold. Multiply elapsed
work by one minus confidence, add the median times confidence, then round
once to the nearest microcredit with halves up. Subtract the debit from the
hold to recover the release. For a median of 10 credits and confidence
0.75, ten minutes at 1× and five at 2× both cost 10. Six minutes at 2×
cost 10.5 if the hold allows it. The immutable `usage_prices` receipt and
ledger transaction commit together. Replay never queries today's model.
