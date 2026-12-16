# Forge agent

Phase D lets you pair a trusted machine, measure a disposable Ubuntu
guest and keep a bounded pool of clean VMs ready. The server stores
inventory and returns the current assignments. [Phase E](credits.md)
adds reservations and credit accounting. The [Phase F pilot](pilot.md) requires explicit server settings and
`--allow-jobs` for runner registration. Standby VMs receive no credentials.

## Try the offline path

Follow the [build and database instructions](../README.md#verification).
With a disposable `FORGE_TEST_DATABASE_URL` and both binaries built, run
the following on macOS or Linux from the repository root.

```sh
(cd cli && cargo test --offline --locked --workspace)
python3 tests/e2e/supervisor.py
```

The Python test launches the real Go server and Rust CLI on loopback.
It supplies a fake Multipass executable and a synthetic template in a
temporary directory. It checks single-use approval, the benchmark response,
inventory, revocation and controls after server shutdown. It kills and
restarts the supervisor, verifies
that it rechecks the same VM, and checks that an unrelated VM survives.
On hosts without room for a new guest, the test seeds the journal with
an existing simulated VM to exercise recovery. Run the script with
`--missing-volume` to exercise this path explicitly.
The Rust tests cover the pool policy independently of host capacity.

## Pair a device

1. Configure the server as in the [quick start](../README.md#quick-start).
   Before starting it, set `FORGE_OPERATOR_TOKEN` to a separate random
   secret of at least 24 characters without whitespace. Keep it available
   to the operator. Leaving it unset disables the enrollment routes and
   enrolled agent connections. The simulator still needs `FORGE_AGENT_TOKEN`.
2. On the contributing machine, use the same OS account that owns the
   Multipass instances. Ensure `curl` and the built `forge` binary are on
   `PATH`. Set `FORGE_SERVER_URL` to the server's HTTPS origin. The default
   `http://127.0.0.1:8080` is for local testing. Set `FORGE_DEVICE_NAME`
   optionally, for example `laptop-1`.
3. Run `forge login`. Open the printed URL in a browser. The operator
   enters the code and operator token at `/devices` and selects **Approve
   code**. The code expires in five minutes. Wait for the CLI to print the
   paired device ID and retain the ID for revocation.
4. Run `forge credits` to check the paired identity and the linked account's
   balances. Amounts are decimal strings in microcredits. Newly paired
   devices report `"credits": null` until an account is linked.

The CLI generates the device secret and saves it with the server origin
in `device.json` after approval. PostgreSQL stores its SHA-256 digest.
Keep the agent directory private. It defaults to `~/.forge` on Unix
(mode 0700) and `%USERPROFILE%\.forge` on Windows. For a custom
`FORGE_STATE_DIR`, use a private directory and the same setting for all
commands and terminals. Keep one identity and supervisor per Multipass
installation. A second login refuses to overwrite an existing credential.

To revoke access, enter the **device ID** and operator token at `/devices`
and select **Revoke device ID**. The server rejects further requests from
that credential. An offline node can only learn of revocation when it
reconnects. Use local `forge stop` for immediate shutdown.

## Run a pool on an opted-in host

These commands use real resources. First follow the [Phase B qualification
guide](../images/ubuntu/README.md) for Multipass 1.17.2 in clone mode.
The supervisor selects the newest stopped, qualified template matching
the driver and recipe revision at startup. A fresh-launch test alone
leaves no template. Set `FORGE_STORAGE_PATH` to an existing path on the
volume holding VM disks if it differs from the agent state volume.

```sh
forge doctor
forge benchmark --live
forge contribute --live --cpu 6 --memory 12GiB --disk 140GiB \
  --max-jobs 2 --warm-vms 1 --ac-only
```

`doctor` checks the client and daemon versions, driver, inventory access
and per-instance purge support. The benchmark uses a disposable clone,
checks guest health and runs the versioned suite as the guest runner
user. It reports the median of three measurements in nanoseconds for
compilation, JavaScript bundling, compression, memory copies, disk writes
and hashing. Save the JSON for operator review. It includes the suite,
Unix timestamp and guest configuration. No score is uploaded. This probe
measures concurrency one. The two-slot example above demonstrates pool
management and needs separate calibration before funded use.

`contribute` runs in the foreground. Its CPU, whole-GiB memory, whole-GiB
disk and job limits apply to the entire pool. Each slot budgets two CPUs,
4096 MiB guest RAM, 512 MiB host overhead and 40 GiB disk. Each retained
qualified template on the driver consumes another 40 GiB of the budget.
The example fits two slots and one template in 120 GiB. Host parallelism,
free memory, free disk, the job limit and a 32-slot protocol limit can
reduce capacity. The host checks reserve 1 GiB free RAM and 8 GiB disk
when adding slots.

The standby target defaults to one. Set `--warm-vms 0` for on-demand
creation. Refill runs one VM operation at a time. A claim uses a ready
guest first, then a compatible guest in preparation, then a vacant slot.
The agent rechecks guest health and retires each claimed VM after use.
Deletion must be confirmed before the slot becomes vacant again.

## Control and recover

Use another terminal as the same user. Commands reach the foreground
process through a Unix socket or a local Windows named pipe.

| Command | Effect |
| --- | --- |
| `forge status` | Print JSON with limits, capacity, power, slot counts, local VM names, template revision and the latest error. |
| `forge pause` | Persist a pause, retire idle guests and let current claims drain. |
| `forge resume` | Clear the pause and reconcile inventory before adding guests. |
| `forge stop` | Request shutdown and cleanup of confirmed pool VMs. Wait for the foreground process to exit. A VM command may still be finishing. |

With `--ac-only`, battery power and unknown power both suspend new
claims and retire standby guests. Check `power` and `limiting` in status.
Without the flag, power is unprobed. A disconnect suspends new claims and
refill. The agent retains existing claims until reconciliation or their
hard deadlines. Restart the supervisor to change limits or the template.

The agent records intended VM operations in `pool.sqlite3` before calling
Multipass. After a crash, rerun the same contribution command. The agent
compares its journal with Multipass and the server's assignment snapshot.
It rechecks known running guests and quarantines uncertain creations.
It never takes ownership based on a VM name prefix alone.

If a clone timed out, record the exact name from status or the foreground
log. Stop the supervisor and inspect Multipass. Confirm that creation is
no longer in progress and the VM is absent before running
`forge pool clear-missing --live <exact-name>`. This clears only an
unconfirmed creation record and refuses a name still in inventory. For
an existing ambiguous VM, investigate ownership first. Keep the journal
until the ambiguity is resolved. For interrupted template qualification
or benchmark probes, use the separate [Phase B recovery procedure](../images/ubuntu/README.md).

The automated checks use simulated Multipass. Real guest timings,
native power changes and live VM recovery on macOS, Linux and Windows
still need host qualification.
