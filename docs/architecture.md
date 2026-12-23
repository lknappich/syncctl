# Architecture

`syncctl` performs **full one-to-one geo-replication** between
self-hosted GitLab instances using only standard infrastructure tooling
and public, documented interfaces. It is a clean-room, independent
implementation — not GitLab Geo and not derived from GitLab EE source.

## Replication paths

### PostgreSQL — physical WAL streaming

The primary replication path for the database is PostgreSQL's native
physical streaming replication:

1. `syncctl pg setup` runs `pg_basebackup` against the primary to seed
   the secondary's data directory.
2. The secondary's WAL receiver connects to the primary using a
   `REPLICATION`-privileged role and a named replication slot.
3. `syncctl serve` observes lag via `pg_stat_replication` (on the
   primary) and `pg_is_in_recovery()` (on the secondary).

This copies every table, ID, timestamp, and encrypted column
byte-for-byte. No application-level logic is involved.

### Git data

Two modes, selected by `primary.git.mode`:

- **rsync** — `rsync` of `/var/opt/gitlab/git-data/repositories` from
  primary to secondary. Requires SSH access to the primary's
  filesystem. Byte-identical copy.
- **fetch** — per-project `git fetch --prune +refs/*:refs/*` driven by
  the project list already present in the replicated DB. Used when
  the primary's filesystem is not directly accessible (different cloud
  provider, etc.). The project list and disk-path mapping are derived
  from the public GitLab CE schema (`projects` + `routes` tables).

### Object storage

- **S3** — cross-region replication is performed by the cloud
  provider (AWS, MinIO, etc.). `syncctl` verifies the replica bucket's
  object count and total size matches the primary, surfacing drift if
  replication lag exceeds the configured threshold.
- **FS** — `rsync` of uploads, artifacts, packages, LFS, and registry
  blob directories.

### Encrypted columns

The secondary shares the primary's `db_key_base` so the GitLab
application itself can decrypt webhook secrets, access tokens, 2FA
seeds, etc. `syncctl dbkey` verifies parity. Our tool never decrypts
anything — it only copies and compares the key bytes.

### Redis

The secondary runs its own empty Redis. Cache/queue state is not a
source of truth and replicating it would risk double-execution on
promotion.

### Sidekiq

Not replicated. In-flight jobs at the moment of primary failure are
the only accepted RPO loss. The secondary's Sidekiq is stopped while in
read-only mode.

## Control plane

`syncctl` is the single binary that orchestrates all of the above:

| Command | Purpose |
|---|---|
| `serve` | Run reconcilers + metrics + webhook + failover loop |
| `pg setup` | Bootstrap a secondary via `pg_basebackup` |
| `pg status` | One-shot PG lag report |
| `sync` | Run one sweep of all reconcilers |
| `dbkey` | Verify `db_key_base` parity |
| `failover` | Promote a secondary (human-gated) |
| `adopt-as-secondary` | Role-swap old primary → secondary |
| `runbook` | Generate Markdown runbook from config |
| `sla` | Print RPO/RTO summary from metrics |
| `doctor` | Prerequisite checks |
| `init` | Interactive config wizard |

## Reconciler model

Each replication component is a `reconciler.Reconciler` — an idempotent
function that observes state and performs repairs when safe. The runner
sweeps all reconcilers on a configurable interval (default 5m). A
single reconciler failure does not abort the others.

Webhooks can trigger near-real-time per-project git fetch outside the
sweep interval, with debouncing to coalesce push bursts.

## Failover

Human-gated by default. The failover controller monitors primary health
via HTTP checks. After 3 consecutive failures (configurable quorum), the
primary is declared down. Promotion runs the sequence: verify primary
down → verify the secondary is a standby → verify `db_key_base` parity →
verify GitLab and PostgreSQL version parity → stop Puma and Sidekiq
(PostgreSQL keeps running) → `pg_ctl promote` → wait until
`pg_is_in_recovery()` is false → disable read-only → start services.

The parity checks block only on a proven mismatch (`db_key_base`, GitLab
major.minor, PostgreSQL major), also with `--force`. A value that cannot
be read, normally because the primary is down, is a warning.

A run that failed before the promotion can simply be repeated. A
secondary that is not in recovery is refused, because it may be left over
from an earlier failover with stale data. `--resume` accepts it (if its
timeline is above 1) to finish a run that stopped after the promotion;
the stop and promote steps are then skipped. `--force` does not imply it
and auto-failover never uses it.

Auto-failover is opt-in and dangerous.

## Sync never writes to a promoted site

Git and file sync (`rsync --delete`, `git fetch --prune`, also when a
webhook triggers it) write to the local disk. `syncctl` does not know which
`secondaries[]` entry is the local host, so they run only while the
PostgreSQL of **every** configured secondary answers
`SELECT pg_is_in_recovery()` with true, over its `secondaries[].postgres`
connection. That needs `postgresql['hot_standby'] = "on"` on every secondary:
with `off` a standby rejects all connections, exactly like a promoted server
recovering from a crash. If one answers false, or cannot be asked, the sync of
all entries is refused, reported as not OK and counted in
`syncctl_sync_refused{component}`; the message names the secondary.

The price: one unreachable replica pauses the git and file sync of all of
them until it answers again or is removed from the config.

The answers are checked before every run and every two seconds while it
lasts. A promotion that `serve` runs itself first cancels the running
syncs, waits for them and starts no new ones until `serve` is restarted.

What remains for a manual `syncctl failover` while a separate `serve`
runs: a sync already running continues for up to about two seconds after
the promotion (up to about twelve if the promoted site's PostgreSQL stops
answering instead). A promoted site is not protected if its
`secondaries[].postgres` points at another server, or if the config of this
`serve` does not list it at all. A server restoring a backup to a point in
time also answers true, like a standby. Stop `serve` before a manual failover
and before restoring a database, and start it again only with the current
roles in the config.

## What this is NOT

- Not GitLab Geo. No GitLab EE code is used or reimplemented.
- Does not read, decompile, or introspect GitLab EE source or binaries.
- Does not use any non-public API endpoint.
- Does not decrypt encrypted columns itself (the GitLab app does that).

See [`AGENTS.md`](../AGENTS.md) for the full clean-room policy.