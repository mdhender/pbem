# Project Workflow

Guidance for agents when working in this repository.

This repository is `pbem`: a turn-oriented file exchange server for play-by-email games.
What we are building, and its scope, are in [CLAUDE.md](CLAUDE.md) and [goals.md](goals.md). Read them before writing code.

## Priorities

Fix bugs before adding features.
When proposing what to work on next, first check for open bugs (`gh issue list --label bug --state open`).
If any are open, propose working on them instead of new features or documentation.
An explicit request from the user takes precedence; do the requested work.

New features follow the milestone order in `goals.md` §12.
The answers in `goals.md` §13 are proposed defaults; ask before treating one as settled.

## Build and test

Prefer `go run` to `go build`:

```sh
go run ./cmd/pbemd -env agent    # the application
go run ./cmd/mockerd             # the design mockup, on http://localhost:1998/
```

Put any binary you do build, and every other scratch artifact, under `tmp/`.
Never write build artifacts or output files to the repository root.
`tmp/` is git-ignored, and `go.mod` has an `ignore` directive that keeps `./...` out of it.
Git does not track `tmp/`, so create it (`mkdir -p tmp`) before the first run in a fresh clone.

The checks, from the repository root:

```sh
go vet ./...
go test ./...
```

Before committing, both must pass if the commit changes Go code, `go.mod`, or `go.sum`.
Documentation-only changes need no checks.

## The agent environment

`pbemd` selects its settings with `-env` (or `PBEM_ENV`): `development`, `test`, `production`, or `agent`.
The `agent` environment is reserved for agents. Always pass `-env agent`; never run as `development` or `production`.

- Shared settings are in `.env.agent`, which is committed and holds no secrets.
- Local settings and secrets are in `.env.agent.local`, which Git ignores. Agents may read and edit it.
- Do not read `.env.development.local`, `.env.production.local`, or `.env.local` without asking.
  They hold the user's own secrets.

The agent environment listens on `localhost:18443` and keeps its database at `tmp/pbem-agent.db`.
Caddy proxies `https://htmx-app.localhost:8443` to that port, so a running agent server is reachable at its public URL.
The user tests on a different port. Stop any server you start, so the port is free for the next run.

The agent database is disposable. Delete it to start from an empty schema.
A new database has no accounts. Make an administrator by printing an invitation link and accepting it:

```sh
go run ./cmd/pbemd -env agent invite -email agent-admin@example.com -admin
```

Use `example.com` addresses for accounts you create; nothing is mailed unless you pass `-send` or tick the box on the form.

Email in the agent environment goes to a Mailgun sandbox, which delivers only to the address in `PBEM_MAILGUN_SANDBOX_TO_ADDR`.
Never send to any other address.

## Database migrations

The schema is the embedded `internal/store/migrations/*.sql`, applied in filename order when the database is opened.

- Until the first production deployment, change the schema by editing `0001_initial.sql` in place, then delete `tmp/pbem-agent.db`.
  A database records only how many migrations it has run, so an edited file is silently skipped on existing databases.
  Tell the user, who must delete their own development database too.
- After the first production deployment, add the next numbered file (`0002_<what>.sql`) and never edit, rename, or reorder a committed migration.
  No production deployment exists yet; ask the user if you are unsure whether that is still true.
- Each migration runs in a transaction. Do not put `PRAGMA` statements in one.

## Verification

Tests are the first line: every change to Go code comes with tests, and `go test ./...` passes.

Tests do not show that the server works. For a change to `pbemd` that a user could observe, also run it and look:

```sh
go run ./cmd/pbemd -env agent
/usr/bin/curl -si https://htmx-app.localhost:8443/healthz
```

Use `/usr/bin/curl`, not Homebrew's; only the system one trusts Caddy's local certificate authority.
If the public URL does not answer but `http://localhost:18443/healthz` does, Caddy is not running. Ask the user to start it; never start it yourself.

Report what you ran and what you saw. If a check was skipped or failed, say so.

## Versioning

- Semantic versioning.
  The current version lives in `version.go` as a `semver.Version` literal (`Major`, `Minor`, `Patch`, `PreRelease`), from `github.com/maloquacious/semver`.
- **Every commit that changes Go code (including `go.mod` and `go.sum`) must bump the version in `version.go`.**
  Documentation-only commits are encouraged to bump it but are not required to.
- Choose the bump by the change: patch for fixes, minor for new features, major for any breaking change.
- Keep the `alpha` pre-release until the user says otherwise.

### Tags

- Don't tag commits.

## Git workflow

- Commit directly to `main`.
  No feature branches or pull requests while the project is in alpha; history is the recovery mechanism.
- Agents are authorized to commit and push each task to `origin` as it is completed, provided all checks pass and Go code changes include a version bump.
- Never commit a `.local` environment file, a database, or anything under `tmp/`.
- Agents are authorized to create GitHub labels as needed.

## CI

Do not create GitHub Actions workflows or other GitHub CI actions.
Run the checks above locally instead.
