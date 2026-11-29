# Data Model

![Data model](data-model.png)

The diagram is drawn in [data-model.svg](data-model.svg). After editing it, regenerate the image:

```sh
rsvg-convert -z 2 docs/data-model.svg -o docs/data-model.png
```

| Entity        | Responsibility                               |
| ------------- | -------------------------------------------- |
| Account       | Authentication and personal identity         |
| SiteRole      | Site-wide administrative permissions         |
| Game          | Game configuration and identity              |
| Membership    | Relationship between account and game        |
| Position      | What a player controls in a game, and its game-specific identifier |
| PositionAssignment | Which member controls a position, and when |
| Turn          | Turn number, deadline and lifecycle          |
| File          | Content metadata, visibility and ownership   |
| Invitation    | Account creation or membership authorization |
| Session       | Authenticated browser sessions               |
| APIToken      | Personal access tokens for the HTTP API/CLI  |
| PasswordReset | Expiring recovery tokens                     |
| AuditEvent    | Significant system actions                   |
| SiteSettings  | Site-wide operational settings and quotas    |

One important distinction is that a **player**'s game identifier is not their account identifier.

For example, a **user** may have **account** 42, play faction 104 in Olympia, and control colony 27 in T'Nyc.
The file export and import system should use game-specific identifiers.

Position is a separate entity. A game's factions, colonies, or characters are positions; a player may control several, and a position can transfer between accounts. Orders and private reports belong to the position, so they follow it when it changes hands.

## Positions

- A **Membership** says an account is a gamemaster or a player in a game. It carries no game identifier.
- A **Position** carries the game identifier (`104`), unique within the game. It can exist with nobody assigned.
- A **PositionAssignment** links a position to a player membership for a span of time. At most one is current per position.
  A transfer ends the current assignment and starts a new one, so the rows are the position's ownership history.
- A **File** that is an order or a private report belongs to the position. The uploading account is recorded, but only as history.

## Files

The database holds file metadata only. Contents are stored on the filesystem under a generated key.
Soft-deleted files past the configured retention window may have their disk contents reclaimed (`purged_at`), while retaining metadata rows for audit history; orders marked `present_at_lock` and published report versions are never purged.
Games enforce storage quotas from `games.quota_bytes` or `site_settings.default_game_quota_bytes`.

## API tokens

Personal access tokens (`api_tokens`) authenticate the `/api/v1/` HTTP API and `pbem` CLI client.
Only the SHA-256 digest is stored; the secret token is displayed once on creation.
A token may be scoped to a single game (`game_id`) or to all games the account gamemasters, and is invalidated immediately on revocation or account suspension.

## Turns

Only one turn per game is open at a time, and orders are accepted only for that turn.
Posting orders for future turns ("vacation mode") is deliberately not supported, because it keeps uploading and locking simple.
