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
15 seconds.

1. The agent sends `inventory` with the current session epoch. The server
   checks the device, revocation, epoch, limits and slot identifiers, then
   stores the inventory for that session. The template is a recipe revision
   shared across nodes. The clone source name stays local.
2. The server returns `assignments` with the complete list of active
   `offer` objects for the device. Each offer has the current session epoch.
   Phase D reads the assignment projection. Until the allocator writes it,
   the list is empty.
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

## Contract tests

Tests process [the shared corpus](fixtures/cases.json) in order with a fixed
clock, current epoch and generation. The schema checks shape. The decoders
also enforce count totals and ordered deadlines. The stateful cases assume
one device and slot. Duplicate command IDs and heartbeat sequences are
scoped to the current session in the foundation fixtures. See the
[gateway tests](../../server/internal/devices/pairing_test.go) and
[pool tests](../../cli/crates/agent/src/pool/tests.rs) for enrolled
sessions. Renewals, lifecycle events and one-use runner credentials
remain future work.
