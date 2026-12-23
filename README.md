# syncctl

`syncctl` is an open-source tool that performs **full one-to-one
geo-replication** between self-hosted GitLab instances — a primary and one
or more secondaries — using only public, documented interfaces and standard
infrastructure tooling. It is **not** GitLab Geo (a paid Premium/Ultimate
feature) and contains no GitLab Enterprise Edition code. This is a
clean-room, independent implementation licensed under Apache-2.0.

## Status

**Active — all core replication paths are implemented and functional.**

| Component | Status | Description |
|---|---|---|
| PostgreSQL streaming | ✅ | Physical WAL streaming via `pg_basebackup` + `pg_stat_replication` lag monitoring |
| Git data (rsync) | ✅ | `rsync --delete --checksum` of the repositories tree |
| Git data (fetch) | ✅ | Per-project `git fetch --prune +refs/*:refs/*` with bounded-parallel workers |
| Object storage (S3) | ✅ | Cross-region replication verification (count + size parity; lists both buckets in full each sweep — raise `sweep_interval` for large buckets) |
| Object storage (FS) | ✅ | `rsync` of uploads/artifacts/LFS/packages/registry dirs |
| Registry | ✅ | Docker Registry v2 API catalog/tag diff (skips on 401) |
| Consistency sweep | ✅ | Row-count comparison + `git fsck` sampling with tolerance band |
| API validator | ✅ | Optional observational count-diff between primary/secondary |
| Webhook receiver | ✅ | Immediate per-project sync with debouncing + concurrency cap |
| Failover | ✅ | Health-check loop + human-gated promotion + role-swap |
| Doctor | ✅ | Prerequisite checks (SSH, PG, replication, db_key_base, secrets and version parity, tools) |
| Init wizard | ✅ | Interactive `syncctl init` config generator |
| Runbook | ✅ | Markdown runbook generation from config |
| SLA report | ✅ | RPO/RTO summary from Prometheus metrics |

### Limitations / non-goals

- **Redis** is not replicated. The secondary runs its own empty Redis.
  Cache/queue state is not a source of truth and would risk
  double-execution on promotion.
- **Sidekiq** is not replicated. In-flight jobs at the moment of primary
  failure are the only accepted RPO loss. Sidekiq is paused on the
  secondary while in read-only mode.
- **Auto-repair** is deferred to Phase 2. Nothing repairs drift today —
  the reconcilers observe and report it. Cloud provider replication is
  the primary path for S3; syncctl verifies parity.
- **No persistent state.** Sweep history, drift state, and failover
  records live in memory and are lost on restart. Use the metrics
  endpoint for anything you need to retain.
- **DNS failover** plugins (route53, cloudflare) are stubbed; manual DNS
  is the default.

## Why

GitLab's built-in Geo is a paid feature. If you operate your own GitLab
servers and want a true 1:1 replica for disaster recovery, geographic
read-scaling, or migration, you should be able to build one with the same
standard tools you already use to run Postgres and object storage:
physical WAL streaming, `rsync`/`git fetch`, and bucket replication. This
project orchestrates those tools with observability, idempotent
reconciliation, and a safe failover flow.

## Architecture

The primary replication path is **infrastructure-level** because only it
can achieve a true byte-identical replica:

- **PostgreSQL** — physical streaming replication (`pg_basebackup` +
  WAL receiver). Copies every table, ID, timestamp, and encrypted column.
- **Git data** — either `rsync` of `/var/opt/gitlab/git-data/repositories`
  or per-project `git fetch --prune +refs/*:refs/*`, driven by the
  project list already present in the replicated DB.
- **Object storage** — S3 cross-region replication (or `rsync` for
  disk-backed uploads/artifacts/LFS/packages/registry blobs).
- **Encrypted columns** — the secondary shares the primary's
  `db_key_base` so it can decrypt webhook secrets, access tokens, 2FA
  seeds, etc. You own both servers, so this is legitimate; it is the
  one secret that must be shared across sites.
- **Redis** — the secondary runs its own empty Redis; not replicated.
- **Sidekiq** — not replicated; in-flight jobs are the only accepted RPO loss.

See [`docs/architecture.md`](docs/architecture.md) for the full design
and the honest limits of each strategy.

## Quickstart

Run syncctl on the **secondary** GitLab server: `pg setup` and the git
`rsync` both work on its local disk. Releases after v1.1.1 carry a setup
script:

```sh
curl -fsSLO https://github.com/lknappich/syncctl/releases/latest/download/install.sh
less install.sh    # read it before running it as root
sudo bash install.sh
```

To check the script first (needs [`gh`](https://cli.github.com/)):

```sh
gh release download --repo lknappich/syncctl --pattern install.sh --pattern '*_checksums.txt'
sha256sum --check --ignore-missing syncctl_*_checksums.txt
gh attestation verify syncctl_*_checksums.txt --repo lknappich/syncctl
```

The script downloads and verifies the newest release, installs it with a
systemd unit, creates a `syncctl` user with an SSH key, writes the config
with `syncctl init` and the secrets to a root-only
`/etc/syncctl/syncctl.env`, offers to pin the SSH host keys, and starts
the service once `doctor` passes. It never bootstraps PostgreSQL itself,
because that deletes the secondary's data directory; it tells you when
to. Run it again to update; `--version vX.Y.Z` picks a release and
`--archive FILE` installs offline.

A failed update leaves you on the old version:

- The new binary checks your config before it is installed. If it rejects
  it, nothing changes and the script shows why.
- After the restart the service must stay up for 20 seconds. Otherwise the
  script restores the previous binary and unit, restarts them, shows the
  log of the failed start and exits with an error.
- A service you had stopped is updated but not started.

The previous versions stay at `/usr/local/bin/syncctl.prev` and
`/etc/systemd/system/syncctl.service.prev`.

### Manual setup

```sh
# 1. Generate a config via the interactive wizard.
syncctl init -o config.yaml

# 2. Export the required environment variables (secrets are env-only).
export PG_CTRL_PASSWORD=...
export PG_REPL_PASSWORD=...
export SEC_REPL_PASSWORD=...
export S3_AK=...
export S3_SK=...

# 3. Validate config and check prerequisites.
syncctl config-validate -c config.yaml
syncctl doctor -c config.yaml

# 4. Bootstrap the secondary's PostgreSQL as a streaming replica.
syncctl pg setup --secondary <name> --data-dir /var/opt/gitlab/postgresql/data

# 5. Verify db_key_base parity between primary and secondary.
syncctl dbkey -c config.yaml

# 6. Start the sync engine (reconcilers + metrics + webhook + failover).
syncctl serve -c config.yaml
```

Before you upgrade GitLab on a replicated pair, read
[`docs/upgrading-gitlab.md`](docs/upgrading-gitlab.md).

## Commands

| Command | Description |
|---|---|
| `syncctl version` | Print build version |
| `syncctl init` | Interactive config wizard |
| `syncctl config-validate` | Load and validate config, print summary |
| `syncctl doctor` | Check prerequisites on primary and secondary |
| `syncctl pg setup` | Bootstrap secondary via `pg_basebackup` |
| `syncctl pg status` | Show PostgreSQL replication lag |
| `syncctl sync` | Run one reconciliation sweep |
| `syncctl dbkey` | Verify `db_key_base` parity |
| `syncctl failover` | Promote a secondary to primary (human-gated) |
| `syncctl adopt-as-secondary` | Role-swap old primary to secondary |
| `syncctl runbook` | Generate operational runbook from config |
| `syncctl sla` | Print RPO/RTO summary scraped from a running `syncctl serve` |
| `syncctl serve` | Run sync engine (reconcilers + metrics + webhook + failover) |

## Security

See [`SECURITY.md`](SECURITY.md) for the full security policy, including:
- SSH host-key verification and sudo trust model
- PostgreSQL TLS defaults (`sslmode=require`)
- `db_key_base` sharing rationale
- Network exposure of the metrics and webhook listeners
- Private vulnerability disclosure process

## Data protection

See [`PRIVACY.md`](PRIVACY.md). Replication copies every table byte for
byte, including names, email addresses, IP addresses, access tokens and
2FA secrets, and the secondary shares `db_key_base` so it can decrypt all
of it. Two points before you deploy:

- **The secondary is not a lower-trust environment.** It is
  credential-equivalent to the primary and needs equivalent controls.
- **Putting the secondary in another country moves personal data across
  a border**, which is regulated in its own right. The example config
  pairs `eu-west-1` with `us-east-1` to show the format — it is not a
  recommendation.

`syncctl` has no telemetry and keeps no state of its own.

## Clean-room policy

See [`AGENTS.md`](AGENTS.md). No contributor may have read GitLab EE
source for the Geo feature, and no non-public endpoints or internal
binaries are used. All replication uses documented Postgres schema,
standard WAL/rsync/git protocols, and public APIs only.

## Development

```sh
make build      # go build ./...
make test       # go test ./...
make vet        # go vet ./...
make lint       # staticcheck ./...
make fmt        # gofmt -w .
make fmt-check  # gofmt -l . (CI gate)
make coverage   # go test -race -coverprofile=coverage.txt ./...
make vuln       # govulncheck ./...
```

Requires Go 1.26+. A `docker-compose` dev stack is provided under
`deployments/dev` for end-to-end testing.

## License

Apache-2.0. See [`LICENSE`](LICENSE).

## Trademarks

GitLab is a registered trademark of GitLab B.V. This project is not
affiliated with, endorsed by, or sponsored by GitLab B.V. References to
GitLab describe the software this tool interoperates with.