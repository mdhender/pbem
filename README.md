# PBeM Exchange (`pbem`)

A turn-oriented file exchange server for play-by-email (PBeM) games — a post office for PBeM games.

Players log in, download their latest turn reports, upload new orders, and leave. Gamemasters lock turns, export bulk order ZIP archives, run their game engine or human adjudication externally, import validated report ZIPs, and publish results atomically. The service knows about games, positions, players, and turns, and nothing about any specific game's rules.

## Features

- **Scoped roles:** Site administrators manage accounts, games, quotas, and settings without implicit access to private game files; gamemasters run their games; players control one or more game-specific positions (factions, colonies, characters) that can transfer between accounts while preserving ownership history.
- **First-class turn lifecycle:** `Draft → Open → Locked → Published → Archived`, with audited reopening, per-game late-order settings, and optional atomic publish-and-open-next.
- **Bulk archive workflow:** Predictable ZIP layouts with `manifest.json` keyed by game-specific position identifiers (never account IDs or email addresses), transactional ZIP validation/preview, versioned post-publication report corrections, and complete-history ZIP exports.
- **Authenticated HTTP API & CLI:** Bearer-token `/api/v1/` endpoints with optional per-game token scoping and a standalone `pbem` CLI client for automating computer-moderated turn cycles.
- **Simple, self-contained deployment:** Single static Go binary (`CGO_ENABLED=0`) with embedded templates, assets, and SQLite migrations; WAL-mode SQLite metadata; local sharded blob storage; Mailgun transactional email (invitations and password resets only); consistent `backup`, `verify-backup`, `restore`, and retention `purge` subcommands.

## Quick start (local development)

```sh
# 1. Start the server
go run ./cmd/pbemd

# 2. In another shell, create the first site administrator (prints a one-time link)
go run ./cmd/pbemd invite -email admin@example.com -admin
```

Open the printed invitation URL in your browser to create the first administrator account.

To inspect the original static UI prototype:

```sh
go run ./cmd/mockerd    # serves on http://localhost:1998/
```

## Operational commands

```sh
go run ./cmd/pbemd invite -email user@example.com [-admin] [-days 7] [-send]
go run ./cmd/pbemd backup -dir /var/backups/pbem -keep 14
go run ./cmd/pbemd verify-backup -file /var/backups/pbem/pbem-backup-*.tar.gz
go run ./cmd/pbemd restore -file /var/backups/pbem/pbem-backup-*.tar.gz -force
go run ./cmd/pbemd purge [-dry-run]
```

## Automation CLI (`pbem`)

Gamemasters and game-engine scripts can drive turn cycles via `/api/v1/` using personal API tokens created at `/account/tokens`:

```sh
export PBEM_URL=https://pbem.example.com
export PBEM_TOKEN=pbem_...

go run ./cmd/pbem whoami
go run ./cmd/pbem games
go run ./cmd/pbem turn lock olympia-g4
go run ./cmd/pbem orders export olympia-g4 -out orders.zip
go run ./cmd/pbem reports import olympia-g4 -file reports.zip -dry-run
go run ./cmd/pbem reports import olympia-g4 -file reports.zip
go run ./cmd/pbem turn publish olympia-g4 -open-next
```

See [cmd/pbem/README.md](cmd/pbem/README.md) for the full CLI reference.

## Documentation

- [goals.md](goals.md) — Product design, scope, non-goals, and settled design decisions.
- [docs/deployment.md](docs/deployment.md) — Production Linux, systemd, Caddy, backup, verification, and restore runbook (configs in [deploy/](deploy/)).
- [docs/model.md](docs/model.md) — Database entities and relationships.
- [cmd/pbem/README.md](cmd/pbem/README.md) — CLI client usage and automated turn-processing example.
- [WORKFLOW.md](WORKFLOW.md) — Development, testing, migration, and versioning conventions.

## Testing

```sh
go vet ./...
go test ./...
```

## License

See [LICENSE](LICENSE) and per-file SPDX headers.
