# Forge

Forge pools trusted machines on a personal network into a shared set of self-hosted GitHub Actions runners (`forge-linux-x64` and `forge-linux-arm64`). A Go control-plane server coordinates capacity and presence, while a Rust agent on each host manages local Ubuntu VMs via Multipass.

For the full design and build roadmap, see:

- [PROJECT.md](PROJECT.md) — Architecture proposal
- [IMPLEMENTATION_PLAN.md](IMPLEMENTATION_PLAN.md) — Build order, component contracts, and acceptance tests

## Repository Layout

```text
.
├── cli/                  # Rust workspace (edition 2024, toolchain 1.99.1)
│   └── crates/
│       ├── agent/        # Protocol v1 frame encoding/decoding and validation
│       ├── benchmark/    # Host benchmarking crate (placeholder)
│       ├── forge/        # CLI binary (`forge simulate-heartbeat`)
│       └── runtime/      # Multipass command boundary (`forge-runtime`)
├── deploy/               # Local Docker Compose & environment template
├── images/ubuntu/        # Ubuntu guest asset notes (Phase B+)
├── protocol/v1/          # Agent WebSocket JSON Schema, spec, and test fixtures
└── server/               # Go server (Go 1.27.1)
    ├── cmd/forge-server/ # Entry point (`start` and `migrate`)
    ├── internal/         # Config, devices gateway, protocol, store, web, service
    └── migrations/       # PostgreSQL schema migrations
```

## Prerequisites

- **Go** `1.27.1` (see `.go-version`)
- **Rust** `1.99.1` (see `cli/rust-toolchain.toml`)
- **Docker** / Docker Compose (for local PostgreSQL `18.6-alpine`)
