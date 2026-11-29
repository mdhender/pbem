-- Initial schema, from docs/model.md and goals.md.
--
-- Conventions:
--   * Every table is STRICT.
--   * Timestamps are INTEGER Unix seconds, UTC. NULL means "has not happened".
--   * Tokens (sessions, invitations, password resets) are never stored; only
--     their SHA-256 digests are, so nobody with database access can use them.
--   * Rows are suspended, retired, archived, hidden or revoked, not deleted.
--   * A table that others must match on game carries UNIQUE (id, game_id), and
--     the referencing table uses a composite foreign key. That is how the
--     schema guarantees a file's turn and position belong to the file's game.

-- Account: authentication and personal identity.
CREATE TABLE accounts (
    id            INTEGER PRIMARY KEY,
    email         TEXT    NOT NULL COLLATE NOCASE UNIQUE,
    display_name  TEXT    NOT NULL,
    password_hash TEXT    NOT NULL,                    -- bcrypt
    status        TEXT    NOT NULL DEFAULT 'active'
                  CHECK (status IN ('active', 'suspended')),
    created_at    INTEGER NOT NULL,
    updated_at    INTEGER NOT NULL
) STRICT;

-- SiteRole: site-wide permissions. A site role grants nothing inside a game.
CREATE TABLE site_roles (
    account_id INTEGER NOT NULL REFERENCES accounts (id),
    role       TEXT    NOT NULL CHECK (role IN ('administrator')),
    granted_by INTEGER REFERENCES accounts (id),       -- NULL for the bootstrap grant
    granted_at INTEGER NOT NULL,
    PRIMARY KEY (account_id, role)
) STRICT, WITHOUT ROWID;

-- Game: configuration and identity.
CREATE TABLE games (
    id                 INTEGER PRIMARY KEY,
    slug               TEXT    NOT NULL UNIQUE,        -- archive prefix, e.g. "olympia-g4"
    name               TEXT    NOT NULL,
    status             TEXT    NOT NULL DEFAULT 'active'
                       CHECK (status IN ('active', 'archived')),
    accept_late_orders INTEGER NOT NULL DEFAULT 0
                       CHECK (accept_late_orders IN (0, 1)),
    quota_bytes        INTEGER                         -- NULL means use site_settings.default_game_quota_bytes
                       CHECK (quota_bytes IS NULL OR quota_bytes > 0),
    created_at         INTEGER NOT NULL,
    archived_at        INTEGER
) STRICT;

-- Membership: one account's role in one game. An account may be both a
-- gamemaster and a player in the same game; those are two memberships.
-- A retired member keeps read-only access to their history.
CREATE TABLE memberships (
    id         INTEGER PRIMARY KEY,
    game_id    INTEGER NOT NULL REFERENCES games (id),
    account_id INTEGER NOT NULL REFERENCES accounts (id),
    role       TEXT    NOT NULL CHECK (role IN ('gamemaster', 'player')),
    status     TEXT    NOT NULL DEFAULT 'active'
               CHECK (status IN ('active', 'retired')),
    created_at INTEGER NOT NULL,
    retired_at INTEGER,
    UNIQUE (game_id, account_id, role),
    UNIQUE (id, game_id)
) STRICT;

CREATE INDEX memberships_account ON memberships (account_id);

-- Position: something a player controls in a game (faction 104, colony 27).
-- The identifier is the game's own, is unique within the game, and is what
-- export/import archives and manifests use. Orders and private reports belong
-- to the position, not to whoever controls it, so they follow it when it
-- changes hands. A position may exist with nobody assigned.
CREATE TABLE positions (
    id           INTEGER PRIMARY KEY,
    game_id      INTEGER NOT NULL REFERENCES games (id),
    identifier   TEXT    NOT NULL,                     -- "104"
    display_name TEXT,                                 -- "The Free Lords of Westmarch"
    status       TEXT    NOT NULL DEFAULT 'active'
                 CHECK (status IN ('active', 'retired')),
    created_at   INTEGER NOT NULL,
    retired_at   INTEGER,
    UNIQUE (game_id, identifier),
    UNIQUE (id, game_id)
) STRICT;

-- PositionAssignment: which player membership controls a position, and when.
-- A transfer ends one row and inserts another; rows are never updated to a
-- different member, so the table is the position's ownership history. At most
-- one assignment per position is current. A member may hold several positions.
CREATE TABLE position_assignments (
    id            INTEGER PRIMARY KEY,
    game_id       INTEGER NOT NULL,
    position_id   INTEGER NOT NULL,
    membership_id INTEGER NOT NULL,
    assigned_by   INTEGER REFERENCES accounts (id),    -- NULL when by accepting an invitation
    assigned_at   INTEGER NOT NULL,
    ended_at      INTEGER,                             -- NULL while current
    FOREIGN KEY (position_id, game_id) REFERENCES positions (id, game_id),
    FOREIGN KEY (membership_id, game_id) REFERENCES memberships (id, game_id),
    CHECK (ended_at IS NULL OR ended_at >= assigned_at)
) STRICT;

CREATE UNIQUE INDEX position_assignments_one_current
    ON position_assignments (position_id) WHERE ended_at IS NULL;
CREATE INDEX position_assignments_position ON position_assignments (position_id, assigned_at);
CREATE INDEX position_assignments_membership ON position_assignments (membership_id);

CREATE TRIGGER position_assignments_player_only
BEFORE INSERT ON position_assignments
WHEN (SELECT role FROM memberships WHERE id = NEW.membership_id) IS NOT 'player'
BEGIN
    SELECT RAISE(ABORT, 'position_assignments: membership is not a player');
END;

-- Turn: number, deadline and lifecycle.
-- Draft -> Open -> Locked -> Published -> Archived; Locked may reopen.
--
-- Only one turn per game is open at a time, and orders are accepted only for
-- that turn. Posting orders for future turns ("vacation mode") is excluded by
-- design: it keeps uploading and locking simple.
CREATE TABLE turns (
    id           INTEGER PRIMARY KEY,
    game_id      INTEGER NOT NULL REFERENCES games (id),
    sequence     INTEGER NOT NULL,                     -- internal ordering
    label        TEXT    NOT NULL,                     -- display label, e.g. "17"
    state        TEXT    NOT NULL DEFAULT 'draft'
                 CHECK (state IN ('draft', 'open', 'locked', 'published', 'archived')),
    deadline_at  INTEGER,                              -- separate from the lock
    created_at   INTEGER NOT NULL,
    opened_at    INTEGER,
    locked_at    INTEGER,
    published_at INTEGER,
    archived_at  INTEGER,
    UNIQUE (game_id, sequence),
    UNIQUE (id, game_id)
) STRICT;

CREATE UNIQUE INDEX turns_one_open_per_game
    ON turns (game_id) WHERE state = 'open';

-- File: content metadata, visibility and ownership. This table holds metadata
-- only. Contents live on the filesystem under storage_key, never under the
-- uploaded name, and never in the database.
--
--   category        turn      position_id
--   order           required  the submitting position
--   private_report  required  the recipient position
--   shared_report   required  NULL
--   resource        NULL      NULL
--   gm_working      optional  NULL
--
-- uploaded_by records the account that performed the upload. It is history,
-- not ownership: access is decided from the position and its assignments.
CREATE TABLE files (
    id                INTEGER PRIMARY KEY,
    game_id           INTEGER NOT NULL REFERENCES games (id),
    turn_id           INTEGER,
    position_id       INTEGER,
    category          TEXT    NOT NULL
                      CHECK (category IN ('order', 'private_report', 'shared_report',
                                          'resource', 'gm_working')),
    uploaded_by       INTEGER NOT NULL REFERENCES accounts (id),
    storage_key       TEXT    NOT NULL UNIQUE,         -- generated identifier
    original_name     TEXT    NOT NULL,                -- as uploaded; display and archives only
    content_type      TEXT    NOT NULL,
    size_bytes        INTEGER NOT NULL CHECK (size_bytes >= 0),
    sha256            TEXT    NOT NULL CHECK (length(sha256) = 64),
    version           INTEGER NOT NULL DEFAULT 1,
    replaces_file_id  INTEGER REFERENCES files (id),   -- previous version, if a correction
    created_at        INTEGER NOT NULL,
    published_at      INTEGER,                         -- reports: NULL while staged
    present_at_lock   INTEGER NOT NULL DEFAULT 0       -- orders: in the set the GM received
                      CHECK (present_at_lock IN (0, 1)),
    hidden_at         INTEGER,                         -- hidden from the position's listing
    deleted_at        INTEGER,                         -- soft delete
    purged_at         INTEGER,                         -- blob removed from disk after retention period
    FOREIGN KEY (turn_id, game_id) REFERENCES turns (id, game_id),
    FOREIGN KEY (position_id, game_id) REFERENCES positions (id, game_id),
    CHECK (category IN ('resource', 'gm_working') OR turn_id IS NOT NULL),
    CHECK (category <> 'resource' OR turn_id IS NULL),
    CHECK ((category IN ('order', 'private_report')) = (position_id IS NOT NULL)),
    CHECK (purged_at IS NULL OR deleted_at IS NOT NULL)
) STRICT;

CREATE INDEX files_turn ON files (turn_id, category);
CREATE INDEX files_position ON files (position_id, turn_id);
CREATE INDEX files_game ON files (game_id, category);
CREATE INDEX files_sha256 ON files (sha256);

-- Invitation: account creation (game_id NULL) or game membership.
-- Single use; accepting with an existing account adds a membership.
-- A player invitation names the position the new member will be assigned;
-- the gamemaster creates that position, unassigned, when issuing it.
-- site_role is granted on acceptance; it is how the first administrator is
-- made. invited_by is NULL when the operator issued the invitation from the
-- command line.
CREATE TABLE invitations (
    id          INTEGER PRIMARY KEY,
    token_hash  TEXT    NOT NULL UNIQUE,
    email       TEXT    NOT NULL COLLATE NOCASE,
    game_id     INTEGER REFERENCES games (id),
    role        TEXT    CHECK (role IN ('gamemaster', 'player')),
    position_id INTEGER,
    site_role   TEXT    CHECK (site_role IN ('administrator')),
    invited_by  INTEGER REFERENCES accounts (id),
    created_at  INTEGER NOT NULL,
    expires_at  INTEGER NOT NULL,
    accepted_at INTEGER,
    accepted_by INTEGER REFERENCES accounts (id),
    revoked_at  INTEGER,
    FOREIGN KEY (position_id, game_id) REFERENCES positions (id, game_id),
    CHECK ((game_id IS NULL) = (role IS NULL)),
    CHECK ((role IS 'player') = (position_id IS NOT NULL))
) STRICT;

CREATE INDEX invitations_email ON invitations (email);
CREATE INDEX invitations_game ON invitations (game_id);

-- Session: an authenticated browser session.
CREATE TABLE sessions (
    id           INTEGER PRIMARY KEY,
    token_hash   TEXT    NOT NULL UNIQUE,
    account_id   INTEGER NOT NULL REFERENCES accounts (id),
    user_agent   TEXT    NOT NULL DEFAULT '',          -- shown to the owner, to tell sessions apart
    created_at   INTEGER NOT NULL,
    last_seen_at INTEGER NOT NULL,
    expires_at   INTEGER NOT NULL,
    revoked_at   INTEGER
) STRICT;

CREATE INDEX sessions_account ON sessions (account_id);

-- APIToken: personal access token for the authenticated HTTP API and CLI.
-- Only the SHA-256 digest is stored; the secret token is shown once on creation.
-- game_id NULL means any game the account manages; non-NULL restricts to that game.
CREATE TABLE api_tokens (
    id           INTEGER PRIMARY KEY,
    token_hash   TEXT    NOT NULL UNIQUE,
    token_prefix TEXT    NOT NULL,
    account_id   INTEGER NOT NULL REFERENCES accounts (id),
    game_id      INTEGER REFERENCES games (id),
    label        TEXT    NOT NULL,
    created_at   INTEGER NOT NULL,
    last_used_at INTEGER,
    expires_at   INTEGER,                              -- NULL means no expiry
    revoked_at   INTEGER
) STRICT;

CREATE INDEX api_tokens_account ON api_tokens (account_id);

-- PasswordReset: an expiring, single-use recovery token. Creating one does
-- not touch the account's current password.
CREATE TABLE password_resets (
    id           INTEGER PRIMARY KEY,
    token_hash   TEXT    NOT NULL UNIQUE,
    account_id   INTEGER NOT NULL REFERENCES accounts (id),
    initiated_by INTEGER REFERENCES accounts (id),     -- NULL when self-service
    created_at   INTEGER NOT NULL,
    expires_at   INTEGER NOT NULL,
    used_at      INTEGER
) STRICT;

CREATE INDEX password_resets_account ON password_resets (account_id);

-- AuditEvent: significant system actions. Append-only.
CREATE TABLE audit_events (
    id               INTEGER PRIMARY KEY,
    occurred_at      INTEGER NOT NULL,
    actor_account_id INTEGER REFERENCES accounts (id), -- NULL for the system
    game_id          INTEGER REFERENCES games (id),
    action           TEXT    NOT NULL,                 -- e.g. "turn.reopen"
    subject_type     TEXT,
    subject_id       INTEGER,
    detail           TEXT    CHECK (detail IS NULL OR json_valid(detail))
) STRICT;

CREATE INDEX audit_events_game ON audit_events (game_id, occurred_at);
CREATE INDEX audit_events_actor ON audit_events (actor_account_id, occurred_at);
CREATE INDEX audit_events_occurred ON audit_events (occurred_at DESC, id DESC);
CREATE INDEX audit_events_action ON audit_events (action, occurred_at);

-- SiteSettings: single-row operational settings and storage defaults.
CREATE TABLE site_settings (
    id                          INTEGER PRIMARY KEY CHECK (id = 1),
    site_name                   TEXT    NOT NULL DEFAULT 'PBeM Exchange',
    invitation_lifetime_days    INTEGER NOT NULL DEFAULT 7
                                CHECK (invitation_lifetime_days BETWEEN 1 AND 30),
    reset_lifetime_minutes      INTEGER NOT NULL DEFAULT 60
                                CHECK (reset_lifetime_minutes BETWEEN 5 AND 1440),
    max_upload_bytes            INTEGER NOT NULL DEFAULT 10485760
                                CHECK (max_upload_bytes > 0),
    default_game_quota_bytes    INTEGER NOT NULL DEFAULT 5368709120
                                CHECK (default_game_quota_bytes > 0),
    deleted_file_retention_days INTEGER NOT NULL DEFAULT 30
                                CHECK (deleted_file_retention_days >= 0),
    updated_at                  INTEGER NOT NULL DEFAULT 0
) STRICT;

INSERT INTO site_settings (id) VALUES (1);
