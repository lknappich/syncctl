# Security Policy

## Supported versions

Only the latest released version is supported. Security fixes are
backported to the current release branch only.

## Reporting a vulnerability

Report security vulnerabilities privately via GitHub's built-in
private vulnerability reporting:

  https://github.com/lknappich/syncctl/security/advisories/new

Do not open a public issue. Include:
- A description of the vulnerability and its impact
- Steps to reproduce (proof of concept if possible)
- Suggested fix (optional)

You will receive a response within 72 hours. Responsible disclosure is
appreciated — we will credit reporters in release notes.

## SSH and sudo trust model

`syncctl` executes SSH commands on the primary and secondary GitLab hosts.
Some of these commands use `sudo` to perform privileged operations.
The following table enumerates every `sudo` command the tool runs:

| Command | Host | Purpose |
|---|---|---|
| `sudo gitlab-ctl stop/start sidekiq` | secondary/old-primary | No background jobs while a site is a replica |
| `sudo gitlab-ctl stop puma`, `stop sidekiq` | secondary | Stop what writes to the database before promotion |
| `sudo gitlab-ctl stop/start` | secondary/old-primary | Start GitLab after promotion; stop/start the old primary during role-swap |
| `sudo -u gitlab-psql psql` (one fixed read-only query) | secondary, old-primary | Check whether PostgreSQL is in recovery (`failover`, `adopt-as-secondary`, and `serve` with `read_only_secondary`) |
| `sudo -u gitlab-psql pg_ctl promote` | secondary | Promote standby to primary during failover |
| `sudo ls -A`, `sudo -u gitlab-psql install`, `sudo -u gitlab-psql tee`, `sudo rm -f` | old-primary | Role-swap: check that the data directory is empty, stage the replication password over stdin, remove it again if the backup fails. Otherwise it stays, readable only by `gitlab-psql`: the new standby connects with it |
| `sudo rm -rf`, `sudo -u gitlab-psql mkdir -m 700 -p` | old-primary | Empty the PostgreSQL data directory (`adopt-as-secondary --wipe-pgdata` only) |
| `sudo -u gitlab-psql pg_basebackup` | old-primary | Re-bootstrap as secondary after role-swap |
| `sudo -u gitlab-psql sed` (one fixed edit) | old-primary | Remove the copied `primary_slot_name`, whose slot does not exist on the new primary |
| `sudo rsync` | primary (remote) | Read git-owned files during rsync |
| `sudo -n rsync` | secondary (local) | Start the pull so that it can switch to the data's account (rsync mode and `fs` storage paths); not used when `syncctl` runs as root |
| `sudo grep` | both | Read root-owned secrets.yml for db_key_base parity check |
| `sudo -n cat /etc/gitlab/gitlab-secrets.json` | primary + secondaries | Read gitlab-secrets.json for whole-file secrets parity check in `doctor` (`internal/secretsparity`) |

### Recommended sudoers configuration

Configure a locked-down sudoers allowlist on each host rather than
granting blanket `NOPASSWD: ALL`. Every rule names its exact arguments: a
wildcard would, depending on the command, give the `syncctl` account
superuser SQL access or root. `rsync` is the exception, see below. Replace
the `<...>` placeholders with the values from your config, and set `-p` in
the `psql` rule to that site's `postgres.port`.

Any site can become the standby, so install the rules on every site. The
`adopt-as-secondary` rules are only needed for a role-swap. The
`--wipe-pgdata` rules let the account delete the PostgreSQL data directory
at any time; add them for the role-swap and remove them afterwards. A `:`,
`,` or `=` in a placeholder value, as in an IPv6 address, has to be written
with a leading `\`.

Example:

```
syncctl ALL=(root) NOPASSWD: /usr/bin/gitlab-ctl stop
syncctl ALL=(root) NOPASSWD: /usr/bin/gitlab-ctl start
syncctl ALL=(root) NOPASSWD: /usr/bin/gitlab-ctl stop puma
syncctl ALL=(root) NOPASSWD: /usr/bin/gitlab-ctl stop sidekiq
syncctl ALL=(root) NOPASSWD: /usr/bin/gitlab-ctl start sidekiq
syncctl ALL=(gitlab-psql) NOPASSWD: /opt/gitlab/embedded/bin/psql -X -h /var/opt/gitlab/postgresql -p 5432 -d postgres -Atc SELECT CASE WHEN pg_is_in_recovery() THEN 'standby' ELSE substring(pg_walfile_name(pg_current_wal_lsn()) for 8) END
syncctl ALL=(gitlab-psql) NOPASSWD: /opt/gitlab/embedded/bin/pg_ctl promote -W -D /var/opt/gitlab/postgresql/data
syncctl ALL=(root) NOPASSWD: /usr/bin/grep -A 20 db_key_base /var/opt/gitlab/gitlab-rails/etc/secrets.yml
syncctl ALL=(root) NOPASSWD: /usr/bin/grep -c db_key_base /var/opt/gitlab/gitlab-rails/etc/secrets.yml
syncctl ALL=(root) NOPASSWD: /usr/bin/grep -c gitlab_rails\\\\\['db_key_base'\\\\\] /etc/gitlab/gitlab.rb
syncctl ALL=(root) NOPASSWD: /usr/bin/cat /etc/gitlab/gitlab-secrets.json
syncctl ALL=(root) NOPASSWD: /usr/bin/rsync *
# adopt-as-secondary, on the old primary
syncctl ALL=(root) NOPASSWD: /usr/bin/ls -A /var/opt/gitlab/postgresql/data
syncctl ALL=(gitlab-psql) NOPASSWD: /usr/bin/install -m 600 /dev/null /var/opt/gitlab/postgresql/.syncctl-pgpass
syncctl ALL=(gitlab-psql) NOPASSWD: /usr/bin/tee /var/opt/gitlab/postgresql/.syncctl-pgpass
Defaults!/opt/gitlab/embedded/bin/pg_basebackup env_keep += "PGPASSFILE"
syncctl ALL=(gitlab-psql) NOPASSWD: /opt/gitlab/embedded/bin/pg_basebackup -w -h <new-primary-host> -p <new-primary-port> -U <replication-user> -D /var/opt/gitlab/postgresql/data -X stream -c fast -R -P
syncctl ALL=(gitlab-psql) NOPASSWD: /usr/bin/sed -i /^primary_slot_name/d /var/opt/gitlab/postgresql/data/postgresql.auto.conf
syncctl ALL=(root) NOPASSWD: /usr/bin/rm -f -- /var/opt/gitlab/postgresql/.syncctl-pgpass
# adopt-as-secondary --wipe-pgdata only
syncctl ALL=(root) NOPASSWD: /usr/bin/rm -rf -- /var/opt/gitlab/postgresql/data
syncctl ALL=(gitlab-psql) NOPASSWD: /usr/bin/mkdir -m 700 -p /var/opt/gitlab/postgresql/data
```

The `rsync` rule is root access for the `syncctl` account: `rsync` can
write any file and run any program it is given with `-e`, and a sudoers
wildcard cannot restrict either. Protect that account accordingly. The
same `/usr/bin/rsync *` rule is what the primary needs for its side.

The `cat` rule must be an exact-argument rule as shown. Never use a
wildcard such as `/usr/bin/cat *`: that would let the `syncctl` account
read any file on the host as root. The command runs as `sudo -n`, so a
missing sudoers rule fails immediately instead of waiting for a password.
`doctor` needs this rule on the primary as well as on every secondary. Its
version parity check needs no sudo rule: it reads the world-readable
`/opt/gitlab/version-manifest.txt` over SSH and asks PostgreSQL for
`server_version_num`.

The secrets parity check transfers the full plaintext
`gitlab-secrets.json` over SSH from each host and holds it in `syncctl`
process memory while it is parsed (like the db_key_base check below). It
is never written to disk, logged, or printed; only per-key digests under
a random per-run HMAC key are compared and only key paths are reported.
Memory wiping is best effort: Go strings and decoder internals cannot be
zeroed.

### What the local rsync runs as

The `git` account on the secondary gets no sudo rights, but it can write
the parents of the directories `syncctl` fills, and so could put a symlink
in their place. The local file access therefore never happens as root,
whether `syncctl` runs as root or not:

| Part | Account |
|---|---|
| `rsync` startup, including the start of the transport and the protocol handshake with the primary | root |
| `ssh` to the primary | the invoking user (`setpriv`, no sudoers rule needed), with its keys and `known_hosts` |
| Creating, writing and deleting local files, including resolving the destination path | `git` for repositories and `fs_paths`, `registry` for the registry path (`--copy-as`) |
| `rsync` on the primary (`sudo rsync`) | root, reading only |

If `syncctl` itself runs as `git`, it writes the `git` paths directly and
needs the `rsync` rule only for the registry path.

The account names are fixed to the Omnibus defaults and are never derived
from the file system. Copied files belong to that account, whoever owns them
on the primary, so list only data owned by `git` in `fs_paths`. A directory that account cannot write is reported as
drift. `--copy-as` needs `rsync` 3.2.0 or later on the secondary; older
versions reject the option and copy nothing.

A symlink can still redirect a pull to anything else its account can
write. For the registry path this means `git` could make `syncctl`
overwrite or delete files owned by `registry`.

On the primary, `rsync` reads as root, so an account that can put a
symlink in place of a source directory there can have other files copied
to the secondary.

### Host key verification

By default `syncctl` uses `StrictHostKeyChecking=accept-new` (TOFU). For
production deployments, pin host keys by setting:

```yaml
ssh:
  known_hosts_file: /etc/syncctl/known_hosts
```

This switches the default to `StrictHostKeyChecking=yes`, refusing
connections to hosts whose key is not in the pinned known_hosts file.

## db_key_base sharing

> Privacy consequence: sharing this key makes the secondary able to
> decrypt every credential the primary holds. See
> [`PRIVACY.md`](PRIVACY.md#the-secondary-is-not-a-lower-trust-environment).

The `db_key_base` is GitLab's Rails secret used to encrypt webhook
secrets, access tokens, 2FA seeds, and other sensitive columns. For a
true 1:1 replica, the secondary must share the primary's `db_key_base`
so the GitLab application itself can decrypt these columns on the
secondary.

This tool copies and verifies the key parity via SSH (`syncctl dbkey`).
It never decrypts anything — it only compares the key bytes. Sharing
`db_key_base` across sites is legitimate when you own both servers and
is the only way to achieve a functional 1:1 replica.

## PostgreSQL TLS

PostgreSQL connections default to `sslmode=require`. Setting
`sslmode: disable` logs a warning and should only be used for local
development. For production, use `verify-ca` or `verify-full` with a
pinned CA certificate:

```yaml
postgres:
  sslmode: verify-full
  ssl_root_cert: /etc/ssl/certs/pg-ca.pem
```

## Network exposure

`syncctl` opens two listeners and makes outbound calls to each site's
`external_url`. None of them authenticate beyond what is described here.

| Listener | Default | Auth | Notes |
|---|---|---|---|
| `/metrics`, `/healthz` | `127.0.0.1:9101` | none | Exposes site names, replication lag, drift counters. Loopback since 1.0; widening `metrics.addr` is deliberate and warns. |
| `/webhook`, `/healthz` | `webhook.addr` | GitLab secret token | Serve over TLS. |

### Webhook receiver

GitLab sends the shared secret in the `X-Gitlab-Token` header on **every**
delivery. Over plain HTTP that token crosses the network in cleartext,
and anyone who observes it can trigger syncs at will. Either terminate
TLS in the receiver:

```yaml
webhook:
  addr: ":9102"
  secret_token: ${WEBHOOK_SECRET_TOKEN}
  tls_cert: /etc/syncctl/webhook.crt
  tls_key: /etc/syncctl/webhook.key
```

or put a TLS-terminating reverse proxy in front of it. Running the
receiver on plaintext HTTP logs a warning at startup.

The token is compared as a SHA-256 digest in constant time, so neither
its value nor its length is observable from response timing.

### Container registry auth realm

The Docker Registry v2 flow answers an unauthenticated request with a 401
naming a token endpoint in its `WWW-Authenticate` header — a value the
responding server controls. Fetching it unconditionally would let a
malicious or compromised registry make `syncctl` issue arbitrary requests
from a host that holds Postgres replication credentials, SSH access to
both sites, and object-storage keys.

A realm is honoured only when its host is one the operator configured —
`registry.url`, the site's `external_url`, or an explicit
`registry.auth_realm` — and only over `https` unless the registry itself
is plain `http`. Redirects are checked against the same set, so an
approved host cannot bounce the request onward.

### external_url scheme

The API validator sends a GitLab personal access token in a
`PRIVATE-TOKEN` header to `<external_url>/api/v4/...`, and the registry
reconciler derives its endpoint the same way. Use `https`. An `http`
URL loads with a warning; any other scheme is rejected.

## No secrets in config files or logs

All secrets should be read from environment variables via `${VAR}`
expansion. The config loader rejects any `${VAR}` reference that is unset
or empty.

A **literal** secret in a field tagged `env:"required"` is rejected at
load, naming every offending field:

```
primary.postgres.password must be an environment reference such as ${MY_SECRET}, not a literal value

Move these values to environment variables and reference them as ${VAR},
or pass --allow-literal-secrets (or SYNCCTL_ALLOW_LITERAL_SECRETS=1) while you migrate
```

This was a warning throughout 0.2.x, which stated the rejection would
land in the next major version. It has.

`--allow-literal-secrets` restores the warning for operators mid-migration.
It logs on every load, so the state cannot be forgotten. It is not
intended to be permanent.

Secret values are never logged or printed.

## Verifying a release

Release archives carry SLSA build provenance: a signed statement, issued
by GitHub's Sigstore instance during the release workflow, that a given
file was produced by this repository at a specific commit. It is the
answer to "did this binary really come from syncctl, built from the
source it claims?".

```sh
gh attestation verify syncctl_1.0.0_linux_amd64.tar.gz --repo lknappich/syncctl
```

That checks the artifact against the attestation without a key to
distribute or rotate — the signing identity is the workflow's own OIDC
token, so a forged artifact would need a signature from this repository's
release job.

Then confirm the archive matches the published checksum file, which is
attested alongside it:

```sh
sha256sum -c syncctl_1.0.0_checksums.txt --ignore-missing
```

An SBOM is published with each archive.

Container images carry the same provenance, attested by digest and stored
alongside the image in the registry:

```sh
gh attestation verify oci://ghcr.io/lknappich/syncctl:<version> --owner lknappich
```

The attestation is bound to the image digest rather than its tag, so it
stays valid for the exact bytes that were published even if a tag is
later repointed.

Image attestation was added after 1.0.0, so the `1.0.0` image itself is
not attested and the command above will report a 404 for it. Release
archives are attested from 1.0.0 onward; images from the first release
after it.

## Data protection

[`PRIVACY.md`](PRIVACY.md) covers what personal data replication moves,
the cross-border implications of a secondary in another jurisdiction,
what reaches logs and metrics, and the absence of telemetry.
