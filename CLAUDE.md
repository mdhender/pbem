# CLAUDE.md

This file provides guidance to Claude Code (claude.ai/code) when working with code in this repository.

**Read [WORKFLOW.md](WORKFLOW.md) before starting work.** It covers how to work here: priorities, the agent environment, checks, migrations, versioning, and the commit-and-push rules.

## Status

All eight MVP milestones of `goals.md` §12 are implemented — authentication (1), administration (2), membership (3), turns (4), player files (5), GM files (6), history (7), and operations (8) — along with the authenticated `/api/v1/` HTTP API and standalone `pbem` CLI client (`goals.md` §11). The repository also holds the design document, the original static prototype, `cmd/mockerd` (a Go server serving that prototype), and production deployment configs under `deploy/`.

- `goals.md` — the design document. Source of truth for scope and behavior; read it before designing anything.
- `mockups/` — the original static prototype ("PBeM Exchange", 54 one-line HTML files). Kept as the design reference; `mockerd` does not read it.
- `cmd/mockerd/` — the served mockup. Standard library only.
- `cmd/pbemd/` — the real server: web routes and handlers, `/api/v1/` Bearer-token HTTP API, embedded templates, stylesheet, and progressive enhancement script (`/static/app.js`), plus operational CLI commands (`invite`, `backup`, `verify-backup`, `restore`, `purge`). `pbemd invite -email ADDR -admin` prints a site-invitation link; that is how the first administrator is made.
- `cmd/pbem/` — standalone CLI client for `/api/v1/` (`whoami`, `games`, `turns`, `turn`, `orders export`, `reports import`), documented in `cmd/pbem/README.md` and backed by `internal/apiclient/`, enabling automated computer-moderated turn processing.
- `deploy/` — production systemd units (`pbemd.service`, `pbem-backup.*`, `pbem-purge.*`), `Caddyfile`, and `pbemd.env.example`.
- `docs/model.md` — the data model the schema follows (`docs/data-model.svg` / `data-model.png`).
- `docs/deployment.md` — Linux/systemd/Caddy deployment, backup, verification, and restore runbook.
- `internal/admin/` — site administration: overview, accounts (including suspension revoking sessions, API tokens, and open resets), games, role assignments (site administrators and game gamemasters), storage/quota management, filterable/exportable audit log (CSV & JSON), and site settings.
- `internal/apiclient/` — Go client for the `/api/v1/` Bearer-token HTTP API.
- `internal/auth/` — accounts, sessions, personal API tokens, invitations (including one-click reissue), password resets, and priority-ordered `My Games` memberships. All rules under **Authentication** below are enforced here, not in the handlers.
- `internal/backup/` — consistent SQLite (`VACUUM INTO`) + blob store `.tar.gz` backups with SHA-256 verification, SQLite `PRAGMA integrity_check`, restore, and retention pruning.
- `internal/cerrs/` — constant sentinel error type.
- `internal/dotenv/` — layered `.env.<env>` and `.env.<env>.local` configuration loader.
- `internal/files/` — local blob storage under generated storage keys and player/GM file exchange rules: order upload/replacement/soft deletion, bulk order ZIP export with `manifest.json`, validated report ZIP import (preview/confirm staging and single-shot API import with dry-run), individual report staging, versioned post-publication corrections, shared game resources, GM working files, turn history with player soft hiding, per-turn and complete-history ZIP exports, per-game storage quota enforcement, retention-policy purging of expired soft-deleted blobs, and authorized attachment downloads.
- `internal/mail/` — Mailgun HTTP client. Mail is disabled when `PBEM_MAILGUN_*` settings are absent.
- `internal/membership/` — gamemaster-scoped membership: game invitations (including reissue), game-specific position identifiers, position assignments/transfers with ownership history, and player retirement/reactivation.
- `internal/store/` — SQLite database (`zombiezen.com/go/sqlite` over `modernc.org/sqlite`, no cgo). `store.Open` applies the embedded `migrations/*.sql` in filename order. See `WORKFLOW.md` for migration rules.
- `internal/turns/` — gamemaster-scoped turn management: turn creation, configuration, lifecycle transitions (Draft → Open → Locked → Published → Archived, plus audited reopen and atomic publish-and-open-next), turn dashboards, and per-game late-order settings.

`.gitignore` excludes `*.db`, `*.zip`, `tmp/`, and root-level `/pbem` and `/mockerd` binaries. Do not leave build output in the repository root; scratch files go under `tmp/`.

## Commands

```sh
go run ./cmd/mockerd                 # serve the mockup on http://localhost:1998/
go run ./cmd/mockerd -port 8080      # -host and -port override the listen address
go run ./cmd/pbemd -env agent        # serve the application; agents always use the agent environment
go run ./cmd/pbemd -env agent invite -email you@example.com -admin   # print an invitation link for a first administrator
go run ./cmd/pbemd -env agent -port 18499 -db tmp/x.db               # flags override PBEM_PORT, PBEM_DATABASE, PBEM_HOST
go run ./cmd/pbemd -env agent backup -dir tmp/backups -keep 14       # create a consistent DB + files backup
go run ./cmd/pbemd verify-backup -file tmp/backups/pbem-backup-*.tar.gz
go run ./cmd/pbemd -env agent purge -dry-run                         # preview expired soft-deleted files eligible for purge
go run ./cmd/pbem -url https://htmx-app.localhost:8443 -token "$PBEM_TOKEN" whoami   # CLI client
go test ./...
go test ./cmd/mockerd -run TestPages/gm-import   # one mockup page
go vet ./...
```

## mockerd

Templates and static files are embedded, so the binary is self-contained and template edits need a restart.

- `pages.go` is the single table of screens: each `page` has a stable `Name`, a route `Path`, a title, a directory section, and an optional tab set. Routes, the header variant, breadcrumbs, tab bars, and the directory at `/` are all derived from it.
- `templates/layout.gohtml` owns the chrome (head, header, breadcrumb, `<h1>`, tabs, notice, footer). Each `templates/pages/<Name>.gohtml` defines only a `content` block.
- Templates link to other pages with `{{url "<Name>"}}`, never a literal path. To move a page, change its `Path` in `pages.go` only.
- To add a screen: add a `page` entry and a matching `templates/pages/<Name>.gohtml`. `newServer` fails at startup if the two disagree, and `TestPages` renders every page and follows every link.
- Every page accepts `POST`, discards the form, and redirects back with `?notice=saved`. Unknown paths render the mockup's own not-found page with status 404.

## Architecture and stack

A turn-oriented file exchange for play-by-email games ("a post office for PBeM games"): players upload orders, gamemasters export orders and import/publish reports, and the site keeps the history. It knows about games, players, and turns but nothing about any game's rules.

Implemented stack:
- Single static Go server executable (`cmd/pbemd`, `CGO_ENABLED=0`) plus optional standalone CLI client (`cmd/pbem`).
- Standard-library `net/http` routing and `html/template` server-rendered HTML with minimal vanilla JS progressive enhancement (`/static/app.js` for drag-and-drop uploads and copy buttons; every workflow works without JS).
- SQLite in WAL mode (`zombiezen.com/go/sqlite` over `modernc.org/sqlite`, no cgo) for metadata; local filesystem sharded blob store for file contents.
- `bcrypt` + `HttpOnly` session cookies for the web UI; Bearer personal API tokens for `/api/v1/`.
- Mailgun HTTP API for transactional email (invitations and password resets only).
- Deployed on Linux behind Caddy with systemd services and timers (`deploy/`, `docs/deployment.md`).

## Design rules that span the whole system

These come from `goals.md` and are easy to violate when working on one piece in isolation.

**Roles are scoped.** An account is an identity; roles are grants within a scope. Site roles (administrator) and game roles (gamemaster, player) are separate. Administrators do **not** implicitly get gamemaster rights and cannot read private game files through admin permissions (in either the web UI or `/api/v1/`). One account can be GM in one game and player in others.

**Game identifiers are not account identifiers.** A game's factions, colonies, or characters are positions, each with a game-specific identifier (e.g. faction 104). Export/import archives, manifests, and API responses use position identifiers, never account IDs. A membership says an account plays in a game; a position assignment says which member controls a position, and when. A player may control several positions, and a position can transfer to another account. Orders and private reports belong to the position, not to the account that uploaded them.

**Turns are first-class with a lifecycle:** Draft → Open → Locked → Published → Archived. Players may upload/replace/delete orders only while Open. GMs may reopen a Locked turn (audited). The submission deadline is separate from the lock; late orders are a per-game setting. Only one turn is open at a time, and orders are accepted only for that turn: posting orders for future turns ("vacation mode") is excluded, to keep uploading and locking simple. Turn numbers use an internal sequence plus a configurable display label.

**Upload is submission.** No separate submit form, comment, or confirm step for player orders.

**Publication is atomic.** Imported reports are staged and previewed, then released to all recipients at once or not at all. Corrections after publication are versioned, not overwritten.

**Deletion is soft.** Players can hide or replace files, and soft-deleted blobs past `site_settings.deleted_file_retention_days` can be reclaimed (`purged_at` set, metadata rows retained). Orders marked `present_at_lock` and published report versions are never purged. Prefer suspension and archival over hard deletion for accounts and games too.

**Bulk archive layout** (GM export/import):

```
<game>-turn-NNN/
    manifest.json          # position IDs, filenames, timestamps, SHA-256
    orders/<position-id>/...
    reports/<position-id>/...
    shared/...
```

**File handling.** Store contents under generated identifiers, never user-supplied filenames; metadata and SHA-256 in SQLite. Enforce per-game storage quotas (`games.quota_bytes` or `site_settings.default_game_quota_bytes`) and `site_settings.max_upload_bytes` across every upload path. Every download goes through an authorization check in the Go application — Caddy must never serve the upload directory or database. Uploaded HTML/SVG/XML/JS reports are served as `application/octet-stream` attachments with a sandboxed CSP, never rendered in the authenticated origin. ZIP imports enforce extraction limits and path-traversal protection, and are transactional.

**Authentication & API security.** Passwords are hashed with `bcrypt.MinCost`; the low cost is a deliberate, accepted risk because the data is not high value, so do not raise it. Invitation-only; no public registration, OAuth, or external identity provider. Invitations and reset links are single-use tokens (default 7 days / 1 hour, configurable in `/admin/settings`). Accepting an invitation with an existing account adds a membership instead of creating a duplicate. An admin-initiated reset sends a link; it never sets a password and does not invalidate the current one. Administrators never see passwords or tokens. Suspension revokes active sessions and API tokens and cancels open password resets.

Tokens (session, invitation, reset, API) are stored only as SHA-256 digests and shown to their holder once; never log one, and never add a way to display one again. Sign-in failures and reset requests must not reveal whether an address has an account. `/api/v1/` endpoints accept `Authorization: Bearer` API tokens only (never session cookies) and enforce optional per-game token scoping. Unsafe web requests are protected by `http.CrossOriginProtection`, so forms carry no CSRF token; every state change must therefore be a `POST`, never a `GET`. The content security policy forbids inline scripts and styles (`default-src 'self'`, enforced by `TestNoInlineStylesOrScripts`); only self-hosted static scripts (`/static/app.js`) are allowed. Only the sign-in page (`/login`) may allow password managers to suggest values; every text/email/password/search/number input on all other pages must carry `autocomplete="off"` and password-manager ignore attributes (`data-1p-ignore`, `data-lpignore="true"`, `data-bwignore="true"`, `data-protonpass-ignore="true"`, `data-form-type="other"`, enforced by `TestOnlyLoginAllowsPasswordManagers`).

**Email** is limited to invitations and password resets. No receipts, reminders, or announcements.

## Scope

`goals.md` §11 lists what is deliberately excluded (forums, messaging, game discovery, order validation, running game engines, public links, payments, email order intake). Do not add these. §12 gives the eight completed MVP milestones; §13 lists open design decisions whose implemented behaviors follow the proposed defaults — confirm with the user before treating them as final.
