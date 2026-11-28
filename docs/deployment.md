# Deployment and Operations

This guide covers building, deploying, backing up, and operating `pbemd` on a Linux server (for example, a small DigitalOcean droplet) behind Caddy with systemd.

## Architecture

- **Single static binary**: `pbemd` embeds its HTML templates, stylesheet, and SQLite migrations. No cgo or external runtime dependencies are required.
- **Database**: SQLite in WAL mode at `/var/lib/pbem/pbem.db`.
- **Blob storage**: uploaded file contents stored under generated hex identifiers in `/var/lib/pbem/files`.
- **Reverse proxy**: Caddy terminates TLS and proxies to `127.0.0.1:18443`. Caddy **must never** serve `/var/lib/pbem/files` or `/var/lib/pbem/pbem.db` directly; every download is authorized by `pbemd`.

## 1. Build the Linux binary

From the repository root (writing build output under `tmp/`):

```sh
mkdir -p tmp
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -o tmp/pbemd ./cmd/pbemd
```

Copy `tmp/pbemd` to `/usr/local/bin/pbemd` on the server (`chmod 0755 /usr/local/bin/pbemd`).

## 2. Provision user, directories, and configuration

```sh
sudo useradd --system --home-dir /var/lib/pbem --shell /usr/sbin/nologin pbem
sudo install -d -o pbem -g pbem -m 0750 /var/lib/pbem /var/lib/pbem/files
sudo install -d -o pbem -g pbem -m 0700 /var/backups/pbem
sudo install -d -o root -g pbem -m 0750 /etc/pbem
```

Copy [deploy/pbemd.env.example](../deploy/pbemd.env.example) to `/etc/pbem/pbemd.env`, fill in your production settings and Mailgun credentials, and lock down permissions:

```sh
sudo chown root:pbem /etc/pbem/pbemd.env
sudo chmod 0640 /etc/pbem/pbemd.env
```

## 3. Install systemd units and Caddy

Install the units from `deploy/`:

```sh
sudo cp deploy/pbemd.service deploy/pbem-backup.service deploy/pbem-backup.timer \
        deploy/pbem-purge.service deploy/pbem-purge.timer /etc/systemd/system/
sudo systemctl daemon-reload
sudo systemctl enable --now pbemd.service
sudo systemctl enable --now pbem-backup.timer pbem-purge.timer
```

Install [deploy/Caddyfile](../deploy/Caddyfile) into `/etc/caddy/Caddyfile` (adjusting the hostname if needed) and reload Caddy:

```sh
sudo systemctl reload caddy
```

Verify the service is healthy:

```sh
curl -fsS https://pbem.pbbgaming.com/healthz
```

## 4. Bootstrap the first administrator

A fresh database has no accounts. Create the first site administrator from the server shell and open the printed link once in a browser:

```sh
sudo -u pbem env $(grep -v '^#' /etc/pbem/pbemd.env | xargs) \
  /usr/local/bin/pbemd -env production invite -email admin@example.com -admin
```

The invitation token is printed once and never stored in plaintext.

## 5. Backups, verification, and restore

`pbemd backup` produces a consistent `.tar.gz` archive containing:

- `pbem.db` — a consistent point-in-time SQLite snapshot created via `VACUUM INTO`
- `files/<xx>/<storage_key>` — every non-purged blob referenced by `pbem.db`, verified against its recorded SHA-256 digest while archiving
- `manifest.json` — archive metadata, database SHA-256, and per-blob checksums

Because backups read the snapshot database to determine which blobs to include, concurrent uploads while the server is live cannot produce a torn backup.

### Create a backup manually

```sh
sudo -u pbem /usr/local/bin/pbemd -env production \
  -db /var/lib/pbem/pbem.db -files /var/lib/pbem/files \
  backup -dir /var/backups/pbem -keep 14
```

### Verify a backup archive

`verify-backup` validates `manifest.json`, checks `pbem.db`'s SHA-256, runs SQLite `PRAGMA integrity_check`, and verifies every referenced blob's size and SHA-256:

```sh
/usr/local/bin/pbemd verify-backup -file /var/backups/pbem/pbem-backup-20261201-031500Z.tar.gz
```

### Off-server backups

Daily local archives in `/var/backups/pbem` should be copied off-server (for example, to DigitalOcean Spaces, S3, or another host) using `rclone`, `restic`, or `rsync`. See the commented `ExecStartPost` line in [deploy/pbem-backup.service](../deploy/pbem-backup.service).

### Restore from a backup

Stop `pbemd` before restoring onto the live paths:

```sh
sudo systemctl stop pbemd
sudo -u pbem /usr/local/bin/pbemd \
  -db /var/lib/pbem/pbem.db -files /var/lib/pbem/files \
  restore -file /var/backups/pbem/pbem-backup-20261201-031500Z.tar.gz -force
sudo systemctl start pbemd
```

`restore` verifies the entire archive before writing anything and refuses to overwrite existing data unless `-force` is passed.

## 6. Storage quotas and retention purge

Site administrators configure default upload limits, default per-game storage quotas, per-game overrides, and deleted-file retention days under `/admin/storage`.

`pbem-purge.timer` runs `pbemd purge` daily to reclaim disk space from soft-deleted files older than the retention window:

```sh
sudo -u pbem /usr/local/bin/pbemd -env production \
  -db /var/lib/pbem/pbem.db -files /var/lib/pbem/files \
  purge -dry-run
```

Orders marked `present_at_lock` and published report versions are never purged; metadata rows remain in SQLite with `purged_at` recorded.

## 7. Upgrades

1. Run a fresh backup (`systemctl start pbem-backup.service`).
2. Replace `/usr/local/bin/pbemd` with the new binary.
3. Restart the service (`systemctl restart pbemd`). Embedded SQLite migrations run automatically at startup.
4. Check `systemctl status pbemd` and `/healthz`.
