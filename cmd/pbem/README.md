# `pbem` — PBeM Exchange CLI Client

`pbem` is the command-line client for the PBeM Exchange authenticated HTTP API (`/api/v1/`). It lets gamemasters and computer-moderated game engines automate turn processing — locking turns, downloading bulk order archives, importing validated report archives, and publishing results — without interacting with the web UI.

## Building and running

Run directly from the repository root:

```sh
go run ./cmd/pbem -h
```

Or build a standalone binary (putting build artifacts under `tmp/` while developing):

```sh
mkdir -p tmp
go build -trimpath -o tmp/pbem ./cmd/pbem
```

For Linux servers:

```sh
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -o tmp/pbem ./cmd/pbem
```

## Authentication

`pbem` authenticates using a personal API token (`pbem_...`) sent as an `Authorization: Bearer` header. Browser session cookies are never used by `/api/v1/`.

1. Sign in to the web interface and open **My account → API tokens** (`/account/tokens`).
2. Create a token with a descriptive label (e.g., `Olympia turn runner`), an optional game scope (recommended for automated engines), and an optional expiration in days.
3. Copy the token immediately — it is displayed once and stored only as a SHA-256 digest on the server.

Tokens inherit the owning account's active gamemaster permissions:

- A token scoped to a specific game receives `403 Forbidden` for any other game.
- Site administrator privileges do **not** grant gamemaster API access; the account must hold an active gamemaster membership for the target game.
- Revoking a token or suspending the owning account invalidates the token immediately.

## Configuration

Global flags must appear **before** the subcommand. Command-line flags take precedence over environment variables.

| Flag | Environment variable | Description |
| --- | --- | --- |
| `-url URL` | `PBEM_URL` | Server base URL (e.g. `https://pbem.pbbgaming.com`) |
| `-token TOKEN` | `PBEM_TOKEN` | Personal API token (`pbem_...`) |
| `-json` | — | Print raw JSON responses (for scripting with `jq`) |
| `-version` | — | Print client version and exit |

Example:

```sh
export PBEM_URL=https://pbem.pbbgaming.com
export PBEM_TOKEN=pbem_...
pbem whoami
```

Store `PBEM_TOKEN` in a restricted file (mode `0600`) or secret manager rather than passing `-token` directly on shared machines where process arguments are visible.

## Game and turn arguments

- **`<game>`** accepts either a game's **slug** (e.g. `olympia-g4`) or its numeric **ID** (e.g. `1`).
- **`[turn]`** accepts:
  - `current` (default when omitted) — the game's current turn (open, locked, draft, published, or archived, matching the GM dashboard)
  - a numeric turn **ID** or **sequence** number (e.g. `17`)
  - a turn display **label** (case-insensitive, e.g. `17` or `"Spring 1901"`)

## Commands

### `whoami`

Show the authenticated account, token label/prefix/scope, and server version.

```sh
pbem whoami
pbem -json whoami
```

### `games`

List active games the authenticated account gamemasters (restricted to the token's game if the token is game-scoped), along with current turn state and order submission counts.

```sh
pbem games
pbem -json games
```

### `turns <game>`

List all turns in a game with ID, sequence, label, state, and deadline.

```sh
pbem turns olympia-g4
```

### `turn status <game> [turn]`

Show detailed status for a turn (defaults to `current`): deadline, submission counts, staged/published report counts, and per-position submission status using game-specific position identifiers.

```sh
pbem turn status olympia-g4
pbem turn status olympia-g4 17
```

### `turn create <game> -label LABEL [-deadline RFC3339]`

Create a new turn in the `draft` state. `-deadline` is optional and must be an RFC 3339 timestamp (UTC recommended).

```sh
pbem turn create olympia-g4 -label 18 -deadline 2026-12-11T18:00:00Z
```

### `turn open <game> <turn>`

Transition a `draft` turn to `open` so players can upload orders. Only one turn per game may be open at a time.

```sh
pbem turn open olympia-g4 18
```

### `turn lock <game> [turn]`

Transition an `open` turn (defaults to `current`) to `locked`, freezing player orders and marking the authoritative `present_at_lock` order set.

```sh
pbem turn lock olympia-g4
```

### `turn reopen <game> <turn> -reason TEXT`

Reopen a `locked` turn back to `open`. A reason is required and is recorded in the audit log.

```sh
pbem turn reopen olympia-g4 17 -reason "Late submission accommodation for faction 104"
```

### `turn publish <game> [turn] [-open-next]`

Atomically release all staged reports for a `locked` turn (defaults to `current`) to their recipients. Pass `-open-next` to open the next draft turn (or create and open the next sequential turn) in the same atomic transaction.

```sh
pbem turn publish olympia-g4
pbem turn publish olympia-g4 -open-next
```

### `turn archive <game> <turn>`

Transition a `published` turn to `archived` (read-only history).

```sh
pbem turn archive olympia-g4 16
```

### `orders export <game> [turn] [-out FILE]`

Download the bulk orders ZIP archive for a turn (defaults to `current`) and write it atomically to disk. When `-out` is omitted, the server's suggested filename (e.g. `olympia-g4-turn-017-orders.zip`) is written to the current working directory.

```sh
pbem orders export olympia-g4 -out orders-17.zip
```

The exported ZIP has the layout:

```text
<game>-turn-NNN/
    manifest.json
    orders/
        <position-id>/
            orders.txt
```

`manifest.json` identifies positions by their game-specific identifiers (never account IDs or email addresses), along with filenames, submission timestamps, sizes, and SHA-256 checksums. Once a turn is locked, the export always contains the authoritative `present_at_lock` set of orders.

### `reports import <game> [turn] -file ARCHIVE.zip [-dry-run]`

Validate and stage a bulk report ZIP archive for a `locked` turn (defaults to `current`).

```sh
pbem reports import olympia-g4 -file reports-17.zip -dry-run
pbem reports import olympia-g4 -file reports-17.zip
```

- With **`-dry-run`**, the server runs full validation (archive layout, path-traversal protection, file size and quota checks, recognized active position identifiers, duplicate/conflict checks) without staging any files.
- Without `-dry-run`, valid archives are staged atomically; if any validation issue occurs, the server returns HTTP `422`, prints every issue, and stages nothing.
- Staged reports remain hidden from players until `pbem turn publish` is run.

Expected report ZIP layout (an optional single top-level wrapper folder such as `olympia-g4-turn-017/` is stripped automatically):

```text
olympia-g4-turn-017/
    reports/
        104/
            report.txt
            map.png
        105/
            report.txt
    shared/
        newsletter.pdf
        world-map.png
```

## Example: automated turn-processing script

```sh
#!/usr/bin/env bash
set -euo pipefail

export PBEM_URL="https://pbem.pbbgaming.com"
export PBEM_TOKEN="$(cat /etc/olympia/pbem.token)"
GAME="olympia-g4"
WORK="$(mktemp -d)"
trap 'rm -rf "$WORK"' EXIT

# 1. Freeze player orders and download the bulk archive.
pbem turn lock "$GAME"
pbem orders export "$GAME" -out "$WORK/orders.zip"

# 2. Run the external game engine (producing $WORK/reports.zip).
/usr/local/bin/run-olympia-turn "$WORK/orders.zip" "$WORK/reports.zip"

# 3. Validate, stage, and atomically publish reports + open next turn.
pbem reports import "$GAME" -file "$WORK/reports.zip" -dry-run
pbem reports import "$GAME" -file "$WORK/reports.zip"
pbem turn publish "$GAME" -open-next
```

## Exit status and errors

- Exit code `0`: command succeeded.
- Exit code `1`: usage, network, authentication, authorization, or API validation error (written to `stderr` prefixed with `pbem:`). When `reports import` fails validation, every offending archive path and reason is listed on `stderr`.
