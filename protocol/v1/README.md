# Forge agent protocol v1

Phase A implements an authenticated simulation on `/v1/agent`. One UTF-8
JSON object per text frame, maximum 16 KiB. Use the exact keys and integer
units in [the schema](messages.schema.json). Reject unknown fields, unknown
versions, and unsupported message directions. Times are UTC to the second.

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

`offer` is a contract fixture only. No live work is dispatched in Phase A.
Tests process [the shared corpus](fixtures/cases.json) in order with a fixed
clock, current epoch and generation. The schema checks shape. The decoders
also enforce count totals and ordered deadlines. The stateful cases assume
one device and slot. Duplicate command IDs and heartbeat sequences are
scoped to the current session. Add inventory, renewals, lifecycle events
and credential delivery alongside their consumers in D–F.
