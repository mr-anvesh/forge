# Forge

Forge pools trusted machines on a personal network for self-hosted GitHub Actions runners (`forge-linux-x64` and `forge-linux-arm64`). A Go server tracks demand and device inventory. A Rust agent manages disposable Ubuntu VMs via Multipass.

The local Go server supports PostgreSQL migrations, health checks and an
authenticated heartbeat from a Rust simulator. Start with the
[quick start](#quick-start). No GitHub installation or VM is required.

**Phase B** adds a Multipass adapter, an Ubuntu template and an opt-in
[two-VM qualification procedure](images/ubuntu/README.md). The lifecycle
has offline tests. Live host compatibility is still pending.

**Phase C** adds [GitHub App setup and demand discovery](docs/github-discovery.md).
The default stays offline. When configured, the server can create scale
sets and display queued jobs. Discovery alone advertises zero capacity.
Use a disposable test repository.

**Phase D** adds [device pairing and the warm VM pool](docs/agent.md).
The supervisor persists its inventory, recovers after restart and accepts
local controls offline. VM creation requires explicit `--live` commands.

**Phase E** adds [atomic reservations and baseline credits](docs/credits.md).
PostgreSQL tests exercise funded acquisition, settlement and recovery
using simulated GitHub and device inputs.

**Phase F** adds an opt-in [single-slot runner pilot](docs/pilot.md).
The server and agent must both enable execution. Tests cover the handoff,
one-use launch, cleanup and settlement with simulated external services.
Live GitHub and Multipass acceptance is pending.

**Phase G** adds opt-in [network scheduling and recovery](docs/network.md).
One allocator shares calibrated slots across repositories and architectures.
PostgreSQL tests cover competing demand, interruption and leader takeover.
Live network qualification is pending.

**Phase H** adds the [operator dashboard and runbook](docs/operations.md),
[hybrid pricing](docs/credits.md#hybrid-pricing), Prometheus metrics and
optional OpenTelemetry traces. Sign in at `/github/` and open `/jobs`.
Unclassified workloads retain benchmark pricing.

- [PROJECT.md](PROJECT.md) — Architecture proposal
- [IMPLEMENTATION_PLAN.md](IMPLEMENTATION_PLAN.md) — Build order, component contracts, and acceptance tests

## Repository Layout

```text
.
├── cli/                  # Rust workspace (edition 2024, toolchain 1.99.1)
│   └── crates/
│       ├── agent/        # Protocol v1, pool policy and SQLite journal
│       ├── benchmark/    # Disposable guest benchmark and result validation
│       ├── forge/        # CLI, supervisor, local control and transport
│       └── runtime/      # Multipass adapter, qualification and SQLite journal
├── deploy/               # Local Docker Compose & environment template
├── images/ubuntu/        # Ubuntu 24.04 cloud-init recipe and qualification guide
├── protocol/v1/          # Agent WebSocket JSON Schema, spec, and test fixtures
├── tests/e2e/            # Cross-language restart test and offline guest checks
└── server/               # Go server (Go 1.27.3)
    ├── cmd/forge-server/ # Entry point (`start` and `migrate`)
    ├── internal/         # Config, devices gateway, protocol, store, web, service
    └── migrations/       # PostgreSQL schema migrations
```

## Prerequisites

- **Go** `1.27.3` (see `.go-version`)
- **Rust** `1.99.1` (see `cli/rust-toolchain.toml`)
- **PostgreSQL** 18, either a dedicated local database or the included
  Docker Compose service (`postgres:18.6-alpine`)
- **Python** 3.10+ for the restart test, using only the standard library
- **curl** for device login, credential checks and the supervisor test
- **Ruby** and **Bash** for the offline Ubuntu recipe check

Use Rustup from `cli/` to pick up the pinned toolchain with rustfmt and
Clippy. On macOS, install the Xcode Command Line Tools. On Linux, install a C
compiler, pkg-config, and OpenSSL development headers for the native TLS
client. On Windows use the MSVC build tools or run the setup inside WSL2.
Go race tests need a working C toolchain. Run all commands below from
the repository root unless a command changes directories.

## Quick start

Start Docker first if using the Compose database. It binds to loopback port
55432 and persists in a named volume. For an existing PostgreSQL service,
skip Compose and substitute a dedicated database URL with schema creation
privileges. The local Compose credentials are for development only.

### macOS, Linux, or WSL2

```sh
docker compose -f deploy/compose.yaml up -d --wait
(cd server && go build -o forge-server ./cmd/forge-server)
(cd cli && cargo build --workspace --locked)
export FORGE_DATABASE_URL='postgres://forge:forge-local@127.0.0.1:55432/forge?sslmode=disable'
export FORGE_AGENT_TOKEN="$(python3 -c 'import secrets; print(secrets.token_hex(32))')"
./server/forge-server start &
forge_pid=$!
```

After the JSON `listening` log, run in the same shell:

```sh
curl --fail http://127.0.0.1:8080/readyz
./cli/target/debug/forge simulate-heartbeat
kill -TERM "$forge_pid"
wait "$forge_pid"
```

### Windows PowerShell

Use Docker Desktop in Linux container mode for the Compose database.

```powershell
docker compose -f deploy/compose.yaml up -d --wait
Push-Location server
go build -o forge-server.exe ./cmd/forge-server
Pop-Location
Push-Location cli
cargo build --workspace --locked
Pop-Location
$env:FORGE_DATABASE_URL = 'postgres://forge:forge-local@127.0.0.1:55432/forge?sslmode=disable'
$env:FORGE_AGENT_TOKEN = python -c 'import secrets; print(secrets.token_hex(32))'
Start-Process -FilePath .\server\forge-server.exe -ArgumentList start
Invoke-WebRequest http://127.0.0.1:8080/readyz
.\cli\target\debug\forge.exe simulate-heartbeat
```

Wait for the listening log before checking readiness. Press Ctrl+C in the
server console to stop it. On any platform use
`docker compose -f deploy/compose.yaml down` to stop the local database
while keeping its volume.

### Expected result

The first simulator invocation against a new database prints an acknowledgement
like this one.

```json
{"v":1,"device_id":"simulator","type":"ack","session_epoch":1,"seq":1}
```

Each connection starts a new session. Restarting the server preserves the
epoch and the latest heartbeat for each session. A duplicate heartbeat in
the same session does not refresh the receipt time. See the
[protocol notes](protocol/v1/README.md) and [fixtures](protocol/v1/fixtures/cases.json).

## Configuration

Process environment variables override built-in defaults. The binaries
do not read files automatically. [deploy/forge.env.example](deploy/forge.env.example)
lists all settings. To use a local copy, fill in the blank token and export
the values before startup. Do not commit local credentials.

| Setting | Purpose and default |
| --- | --- |
| `FORGE_DATABASE_URL` | Required by the server. PostgreSQL connection string. |
| `FORGE_ADDR` | HTTP bind address, default `127.0.0.1:8080`. |
| `FORGE_DEVICE_ID` | Single authorized simulator identity, default `simulator` on both sides. |
| `FORGE_AGENT_TOKEN` | Required shared simulator token. Generate a random hex string of at least 16 characters. |
| `FORGE_AGENT_URL` | Simulator endpoint, default `ws://127.0.0.1:8080/v1/agent`. |
| `FORGE_OPERATOR_TOKEN` | Optional server secret enabling device approval and revocation. At least 24 characters without whitespace, distinct from the simulator token. |
| `FORGE_SERVER_URL` | Server origin used by `forge login`. Defaults to `http://127.0.0.1:8080`. |
| `FORGE_DEVICE_NAME` | Optional enrollment name. Defaults to OS and architecture. |
| `FORGE_STATE_DIR` | Private agent directory. Defaults to `.forge` under the user home directory. |
| `FORGE_STORAGE_PATH` | Existing path on the Multipass disk volume for free-space checks. Defaults to the state directory. |
| `FORGE_TLS_CERT`, `FORGE_TLS_KEY` | Supply both PEM paths to enable HTTPS and WSS. Required outside numeric loopback. |
| `FORGE_PILOT_SET_ID`, `FORGE_PILOT_DEVICE_ID` | Optional local scale set and paired device for the [runner pilot](docs/pilot.md). Leave both unset for discovery or network mode. |
| `FORGE_NETWORK_SET_IDS` | Comma-separated local scale-set IDs for [network execution](docs/network.md). Mutually exclusive with pilot settings. Unset by default. |
| `FORGE_METRICS_TOKEN` | Optional dedicated bearer secret for `GET /metrics`. At least 24 characters, distinct from agent and operator secrets. |
| `OTEL_EXPORTER_OTLP_TRACES_ENDPOINT` | Optional trusted OTLP/HTTP trace URL including the trace path. |
| `FORGE_TEST_DATABASE_URL` | Opts into PostgreSQL integration tests. Use a dedicated disposable test database. |

For a LAN listener, use a certificate trusted by the client OS and set
`FORGE_AGENT_URL` to a matching `wss://` hostname and port. Keep the database
URL, operator token and TLS private key on the server. For enrolled agents
use the corresponding `https://` origin in `FORGE_SERVER_URL` at login.

`forge-server migrate` applies embedded migrations and exits. `start`
applies them automatically. Changes to already-applied SQL fail the checksum
check. Add a new numbered file and rebuild instead. `GET /livez` checks
HTTP availability. `GET /readyz` also checks PostgreSQL and returns 503
when unavailable. Logs go to stderr as JSON. SIGINT and SIGTERM cancel the
service context, close agent connections, and drain workers before the
database pool closes. With GitHub enabled the server also supervises REST
discovery and one scale-set session per active label. The optional pilot also reconciles its single slot and credit holds.

## Verification

After fetching dependencies once, the fast suite uses no external services.
The WebSocket shutdown test opens a temporary loopback listener.

```sh
(cd server && go mod download && go test -run '^$' ./...)
(cd cli && cargo fetch --locked)
(cd server && test -z "$(gofmt -l .)" && GOPROXY=off go vet ./... && GOPROXY=off go test -race ./...)
(cd cli && cargo fmt --all --check && cargo clippy --offline --workspace --locked --all-targets -- -D warnings && cargo test --offline --workspace --locked)
ruby tests/e2e/ubuntu_recipe.rb
```

For the database and cross-language tests, build the binaries first. In a
fresh Compose environment, use the dedicated local development database
below, or substitute a separate test database. The Go test creates and
drops its own schema. The smoke test migrates the target database and
retains its two synthetic sessions so you can inspect them.

```sh
export FORGE_TEST_DATABASE_URL="$FORGE_DATABASE_URL"
export FORGE_TEST_AGENT="$PWD/cli/target/debug/forge"
(cd server && go test -race -count=1 ./internal/store ./internal/github ./internal/devices)
python3 tests/e2e/heartbeat.py
python3 tests/e2e/supervisor.py
```

The smoke test starts two consecutive servers on ephemeral loopback
ports, verifies health and token rejection, and expects epochs 1 and 2
for a fresh device ID. The Unix supervisor test uses a fake Multipass
executable, a temporary state directory and a synthetic enrolled device.
It exercises approval, inventory, restart, revocation
and local control with the server stopped. [GitHub Actions](.github/workflows/ci.yml) runs
the language and integration checks on independent hosted runners.
