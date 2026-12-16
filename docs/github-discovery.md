# GitHub App setup and runner discovery

**Phase C observes jobs. It cannot run them yet.** The Go server can create
repository-scoped scale sets on GitHub.com and watch demand. It advertises
zero capacity. Only tests enable [funded reservations](credits.md). No agent
receives a job or a registration credential in this phase.

Use a single server connected to PostgreSQL. By default, the GitHub
integration is off. Leave the GitHub settings and `FORGE_BASE_URL` empty to
keep using [the local heartbeat simulator](../README.md#quick-start).

## Verify without connecting to GitHub

From the repository root, use Go 1.27.3 (required by the pinned
[scale-set SDK](https://github.com/actions/scaleset/releases/tag/v0.5.0)).
After the initial dependency download, the tests use a fake HTTP transport,
scripted sessions, a real SDK listener and a temporary PostgreSQL schema.
No GitHub credentials, public endpoint, or Multipass installation is needed.

```sh
(cd server && go test -race -count=1 ./internal/config ./internal/github)
# Include the database-backed tests using a disposable local database.
export FORGE_TEST_DATABASE_URL='postgres://forge:forge-local@127.0.0.1:55432/forge?sslmode=disable'
(cd server && go test -race -count=1 -v ./internal/github)
```

The first command skips database scenarios when the variable is absent.
The second assumes the [Compose service](../deploy/compose.yaml) is running.
Each database test creates, migrates, and drops only its own schema.
The [fixtures](../server/internal/github/testdata/) represent a synthetic
workflow run and its second attempt. They contain no tokens or live payloads.

## Connect a disposable test repository

This step is optional. Enabling a label **creates a remote scale set**.
Choose a repository you administer and keep existing workflows on their
normal runners until Forge has execution capacity.

1. Register a GitHub App with a browser callback of
   `http://127.0.0.1:8080/github/callback` for local use. For network access,
   register the corresponding HTTPS URL. Use the same scheme, hostname
   and port when opening Forge. The callback is a browser redirect. You
   can leave webhooks disabled on a private network.
2. Grant repository **Administration read/write** for runner management,
   **Actions read** for jobs and runs, and **Metadata read**. Administration
   is a broad grant. Install the App only on selected test repositories.
   See [GitHub's runner management permissions](https://docs.github.com/en/actions/how-tos/manage-runners/use-actions-runner-controller/authenticate-to-the-api).
3. Generate an RSA private key. Keep the PEM file outside the repository
   and restrict access to the server account. Export the settings below in
   the server process alongside the required database URL and simulator
   token. Forge reads process variables, not a dotenv file.
4. Rebuild and start the server as in the README. Open `/github/` and sign
   in. The app uses [GitHub's user authorization flow](https://docs.github.com/en/apps/creating-github-apps/authenticating-with-a-github-app/generating-a-user-access-token-for-a-github-app)
   with PKCE and single-use state. Only the configured numeric operator ID
   can sign in. User tokens stay in server memory. Sessions expire after
   30 minutes or a restart.
5. Select a repository and Linux architecture, then choose **Enable scale
   set**. The server checks user admin access, installation permissions,
   repository identity and visible label conflicts. Repeat to enable the
   other architecture. The labels are `forge-linux-arm64` and
   `forge-linux-x64`. A second enable for the same owned set revalidates
   its stored ID. Forge refuses to adopt a different set with the same name.

| Server setting | Value |
| --- | --- |
| `FORGE_BASE_URL` | Origin without a path, such as `http://127.0.0.1:8080`. HTTP is limited to numeric loopback. |
| `FORGE_GITHUB_CLIENT_ID` | App client ID used for sign-in and App JWTs. |
| `FORGE_GITHUB_CLIENT_SECRET` | App client secret. Keep it out of URLs and agent configuration. |
| `FORGE_GITHUB_KEY_FILE` | Path to the server-readable PEM. |
| `FORGE_GITHUB_OPERATOR_ID` | Numeric GitHub user ID of the local operator, distinct from the App and installation IDs. |
| `FORGE_GITHUB_WEBHOOK_SECRET` | Optional. Use a high-entropy shared secret of at least 16 bytes if deliveries are enabled. |

## How discovery works

- One long-poll listener watches each active scale set. The server checks
  the recorded remote ID and label when starting or reconnecting. The
  listener persists initial statistics and preserves counts through idle
  polls. **Assigned** comes from GitHub's snapshot, including running jobs.
- One REST loop per active repository scans after startup and waits one
  minute between scans. **Queued** reflects matching REST job attempts.
  Reload the setup page to refresh counts. A positive queue and zero
  assignments can coexist. Neither count authorizes a VM launch.
- Each scan has a 45-second deadline. It reads up to two 100-run pages
  each for queued and in-progress runs, rotates through eight candidates,
  revisits four oldest open attempts, and checks two recent completions.
  It examines up to five 100-job pages per attempt. These bounds suit a
  small network. A busy repository may have jobs outside the scan window.
  Rate-limit responses delay new REST requests.
- Optional webhook delivery requires an HTTPS endpoint reachable by GitHub.
  Configure JSON payloads at `/github/webhooks` with the same secret and
  subscribe to workflow job events. Installation changes are also handled.
  Forge verifies HMAC-SHA256 over the original bytes and commits each
  delivery ID with its state changes before responding. A late queued event
  cannot reopen a completed attempt.
- Repository removal, installation suspension, or a confirmed ownership
  mismatch pauses discovery. Restore access in GitHub and explicitly
  re-enable the label after checking the installation and runner identity.
  If remote creation was interrupted, inspect the existing scale set before
  retrying. A missing local binding requires manual reconciliation.
- Disabling the integration or stopping Forge closes local discovery
  sessions. Existing GitHub scale sets and PostgreSQL records are retained.
  The server never deletes a remote set during shutdown.

## Acceptance checks

**Local simulation** — With webhooks off, REST finds a queued job at zero
capacity. A single simulated slot rotates only after the previous poll is
resolved. A reservation and request ID commit before acquisition. Verify
duplicate delivery, cancellation, and restart after a lost response. A
pending acquisition remains unavailable until assignment or completion
evidence resolves it. No automatic replay, JIT issuance, or VM launch.

**Live check still needed** — On a test installation, enable one label,
dispatch a manual test job targeting it and observe the queue. Record
whether GitHub emits messages at zero advertised capacity. Cancel the job
in GitHub and verify the queued count returns to zero. Confirm both
architectures, actual permissions, listener reconnect, and installation
removal. Do not treat this release as a functioning runner. Phase F connects
live GitHub demand and runner delivery to the credit ledger.
