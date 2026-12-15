# Ubuntu VM qualification

Phase B checks whether a trusted host can prepare disposable Ubuntu 24.04
guests with the tools Forge expects. A successful clone test leaves a
**stopped, unregistered template**. It never requests GitHub credentials,
executes a repository workflow, or advertises capacity to the server.

## Offline checks

From the repository root, with dependencies already cached:

```sh
(cd cli && cargo test --workspace --offline --locked)
ruby tests/e2e/ubuntu_recipe.rb
```

The Rust suite uses an in-memory Multipass substitute and a temporary
SQLite journal. The [recipe test](../../tests/e2e/ubuntu_recipe.rb) parses
cloud-config, checks Bash syntax and runner pins, and runs the marker
fixture in a temporary directory with a fake Docker executable. Neither
test needs Multipass, a running Docker daemon, or network access.

These checks do not establish that cloud-init completed on real hardware,
that native Docker works, or that a driver cleans up correctly. The matrix
below records the remaining **live** tests.

| Host | Initial driver | Guest | Live status |
| --- | --- | --- | --- |
| Apple Silicon macOS | QEMU | ARM64 | Pending |
| Intel macOS | QEMU | x64 | Pending |
| Linux with KVM | QEMU | x64 or ARM64 | Pending |
| Windows x64 | HCS | x64 | Pending |

## Explicit live test

Use a disposable test environment with admin-approved [Multipass
1.17.2](https://github.com/canonical/multipass/releases/tag/v1.17.2) and
outbound DNS/HTTPS access to Ubuntu, Docker and GitHub. The CLI never
installs Multipass, changes the host driver, or starts this test implicitly.
Run all commands as the same local user, using the same state directory.
Close competing VM provisioning tasks before measuring disk use.

1. From `cli/`, build with `cargo build --locked -p forge`. The examples
   below use `target/debug/forge`. On Windows use `.\target\debug\forge.exe`.
2. Run `target/debug/forge doctor`. Record the JSON output showing client,
   daemon, driver, architecture, host OS and effective inventory access.
   This probes the daemon and checks the version-specific delete option.
   Actual create, clone and delete privileges are tested only by qualification.
3. Choose an existing path **on the volume containing Multipass storage**.
   This argument identifies the filesystem to measure. It does not relocate
   VM disks. Use `/` only if that is the backing volume. Windows example:
   `.\target\debug\forge.exe vm qualify --live C:\`.
4. Ensure capacity for two running guests (4 vCPUs and 8 GiB RAM combined,
   plus host overhead). Three 40 GiB virtual disks include the template.
   The preflight requires 128 GiB free, including an 8 GiB margin. The
   operator must confirm CPU and RAM headroom before the test.
5. Run the following **only when ready to create VMs**:

```sh
target/debug/forge vm qualify --live / > qualification.json
```

The CLI launches the embedded [runner.yaml](runner.yaml), verifies the base,
resets cloud-init and machine identity for the next boot, then stops it.
It clones two instances in sequence and keeps the first running while
checking the second. Each guest must pass all of these checks:

- Ubuntu 24.04, native CPU architecture, two visible CPUs, approximately
  4 GiB guest RAM after kernel reservations, a 40 GiB disk, and at least
  20 GiB free where the workflow runs.
- A running Multipass instance with no host directories mounted. Both
  guests must remain running until the second fixture finishes.
- No prior runner configuration or workspace, a completed cloud-init run,
  host/guest clock difference within 60 seconds, working DNS and HTTPS.
- A unique machine ID and Ed25519 SSH host key fingerprint compared with
  the template and the other guest. The pinned runner and installed tools
  must match. The non-root `runner` user must have Docker access.
- An empty fixture workspace with no inherited marker, Docker volume,
  or test image. The guest writes its own markers, creates a volume and
  builds an image from scratch with no external base-image pull.

Both probes are stopped, individually purged and checked for absence.
Only then is the candidate marked qualified. Older qualified templates
are preserved. Repeated successful runs retain additional templates, so
budget for them and inspect inventory before running again.

The JSON report records template and probe names, host configuration, tool
versions, identity checks, storage observations, preparation, clone, boot,
check and cleanup times in milliseconds. Disk growth is a **volume-wide
free-space delta** that includes other host activity. It is not a per-VM
allocation measurement. In fresh mode launch includes boot, so separate
boot timing is not meaningful. Keep results local until reviewed.

### Fresh launch comparison

If cloning fails, reconcile any unfinished run first. Then explicitly run
`target/debug/forge vm qualify --live / --fresh` on the correct volume.
This creates two fully provisioned instances without cloning and retains
neither. It requires 88 GiB free. A passing fresh test does not qualify
the clone path. Record the report separately.

### Recovery

State lives in `~/.forge/qualification.sqlite3` or in `FORGE_STATE_DIR`.
On Windows the default uses `USERPROFILE`. One process holds the local
journal lock. Each unique name is recorded before invoking Multipass.
A successful create changes the record from pending to confirmed.
A timeout can leave the Multipass daemon working in the background.

- Inspect `multipass list --format json` after interruption. Run
  `target/debug/forge vm recover --live` to retry cleanup of confirmed
  incomplete test instances. It skips qualified templates, unconfirmed
  creations and unrelated names. Unknown or transitional states block
  cleanup until reconciled. Never use a global purge.
- For a pending creation, confirm the daemon has finished and investigate
  the exact name in the error. Forge cannot establish ownership when
  the original command never confirmed creation. Resolve any remaining
  instance through Multipass only after verifying its ownership.
- Once the name is absent and no create is still in progress, use
  `target/debug/forge vm recover --live --clear-missing EXACT_NAME` to
  acknowledge that pending entry. This only clears the journal record.
  Rerun recovery before retrying qualification.

## Updating the recipe

The CLI embeds the recipe at compile time. Update the revision and both
architecture pins together with the Rust constants and offline fixture.
The SHA-256 values come from [Actions runner 2.339.0](https://github.com/actions/runner/releases/tag/v2.339.0).
Docker Engine, Buildx and Compose come from [Docker's Ubuntu repository](https://docs.docker.com/engine/install/ubuntu/).
Distribution packages resolve at provisioning time. Each guest stores
the resolved versions in `/etc/forge/packages.lock` and reports its digest
along with the tool versions. Rebuild the CLI, qualify a new template,
and retain the previous revision until its replacement passes.
