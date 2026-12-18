# Forge agent protocol v1

Both the simulator and enrolled agents authenticate on `/v1/agent`. One UTF-8
JSON object per text frame, maximum 16 KiB. Use the exact keys and integer
units in [the schema](messages.schema.json). Reject unknown fields, unknown
versions, and unsupported message directions. Offer timestamps use UTC to
the second. Inventory claim deadlines are Unix seconds.

## Simulator

1. Send `hello` with the configured device ID. The server atomically increments
   its epoch and returns `welcome`. This invalidates any prior session.
2. Send `heartbeat` with that epoch and a sequence starting at 1. A newer
   sequence replaces the previous inventory. The server returns `ack` with
   the accepted epoch and sequence. Repeating the latest frame returns the
   same ack without advancing the receipt time. Reusing a sequence with
   different data or sending an older epoch/sequence closes the connection.
3. Slot counts are disjoint. Report total physical slots including occupied
   ones. During drain, keep reporting existing slots until removal. The
   simulation never offers schedulable capacity to GitHub.

## Enrolled agent

Use the [device credential](../../docs/agent.md#pair-a-device) as a bearer
token. After `hello` and `welcome`, repeat the following exchange every
15 seconds. Agents opting into job execution set `runner: true`
in inventory and exchange snapshots every three seconds.

1. The agent sends `inventory` with the current session epoch. The server
   checks the device, revocation, epoch, limits and slot identifiers, then
   stores the inventory for that session. The template is a recipe revision
   shared across nodes. The clone source name stays local.
2. The server returns `assignments` with the complete list of active
   `offer` objects for the device. Each offer has the current session epoch.
   A pilot offer requires an assigned GitHub request and a funded lease.
   Network offers require funded capacity within the assigned count for
   the scale set. Each snapshot carries at most one offer per slot.
3. The agent sends the matching aggregate `heartbeat` and waits for `ack`
   before applying the snapshot. Quarantined slots count as retiring in
   the aggregate. Missing or invalid replies suspend refill. An explicit
   empty assignment list retires outstanding claims. A disconnect preserves
   them subject to local deadlines and shutdown.

Example exchange for a pool with one idle VM

```json
{"v":1,"type":"inventory","device_id":"node-04","session_epoch":12,
 "template":"ubuntu-24.04-r1","driver":"qemu","power":"ac","accepting":true,
 "limits":{"cpu":6,"memory_mib":12288,"disk_gib":140,"max_jobs":2,"warm":1,"ac_only":true},
 "slots":[{"slot":0,"vm":"forge-pool-abc","stage":"ready","claim":null}]}
```

```json
{"v":1,"type":"assignments","device_id":"node-04","session_epoch":12,"offers":[]}
```

Reject an inventory containing duplicate slot numbers, VM names, command
IDs or lease IDs. An AC-only device cannot accept work on battery or
unknown power. Reject snapshots with mixed leader epochs, duplicate slot,
lease or command IDs, stale epochs, or slots outside 0–31.

## Remote drain and observations

A complete assignment snapshot can include `drain: true`. The agent persists
that state independently of local pause, rejects new work and retires idle
guests. An absent or false flag on the next valid snapshot clears remote
drain. The server independently rejects reservations on drained devices.

Inventory may include `growth` with aggregate nonnegative `memory_bytes`,
`disk_bytes` and a `samples` count no larger than the reported VM count.
These measurements never affect payment. Optional `diagnostic` is one of
the fixed operation codes listed in the schema. The gateway removes it
before storing inventory and retains the latest code separately for 15
minutes. Upgrade both endpoints together before using these optional fields.

## Single-use launch

A slot with a matching claim and stage `ready` reports guest readiness
after a fresh health check. The server can attach one optional `launch`
object to an assignments reply containing one or more offers. Its
`command_id` must match exactly one offer, `vm` must match the owned guest, and
`jit_config` contains a one-use base64 credential. Never log the reply or
save it to either journal. Only act after the matching heartbeat ack.

The agent persists `launching` before handing the credential to the VM
worker and reports `running` after bootstrap. Both stages require a claim.
A repeated offer preserves the claim and never implies another launch.
Omitting an offer from a complete snapshot withdraws it. After verified removal, subsequent
inventory must omit the old VM and claim. An expired or declined offer
cannot issue a credential without a valid claim. See [pilot recovery](../../docs/pilot.md).

## Contract tests

Tests process [the shared corpus](fixtures/cases.json) in order with a fixed
clock, current epoch and generation. The schema checks shape. The decoders
also enforce count totals and ordered deadlines. The stateful cases assume
one device and slot. Duplicate command IDs and heartbeat sequences are
scoped to the current session in the foundation fixtures. See the
[gateway tests](../../server/internal/devices/pairing_test.go) and
[pool tests](../../cli/crates/agent/src/pool/tests.rs) for enrolled
sessions. The [pilot test](../../server/internal/github/supervisor_test.go)
exercises delivery across both languages. Renewals remain future work.
