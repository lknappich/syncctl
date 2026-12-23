# Upgrading GitLab on a replicated pair

This runbook is for a GitLab CE primary and a secondary replicated by
syncctl, both installed with the Linux (Omnibus) package.

**Nobody has run this runbook end to end.** No test in this repository
upgrades GitLab. Rehearse it on a copy of your pair first. Steps marked
*verify in a test environment first* are not answered by the public docs.

## How the pair affects an upgrade

- The secondary's PostgreSQL is a physical streaming standby. It is
  read-only. Database migrations run only on the primary and reach the
  secondary over WAL. Anything on the secondary that migrates or writes to
  the database fails.
- Primary and secondary must run the same PostgreSQL major version
  ([PostgreSQL docs](https://www.postgresql.org/docs/current/warm-standby.html)).
- A PostgreSQL major upgrade of the primary breaks the standby. You must
  re-base it (copy the whole database again).

## 1. Before you start

1. Schedule downtime. GitLab's
   [zero-downtime procedure](https://docs.gitlab.com/update/zero_downtime/)
   is written for multi-node environments and is not covered here.

2. Find the required
   [upgrade stops](https://docs.gitlab.com/update/upgrade_paths/) between your
   version and the target. Run this whole runbook once per stop.

3. Read the [upgrade plan](https://docs.gitlab.com/update/plan_your_upgrade/)
   and the version notes for your target.

4. Note the installed GitLab version on **both** sites
   ([version manifest](https://docs.gitlab.com/administration/package_information/)):

   ```sh
   sudo head -n 1 /opt/gitlab/version-manifest.txt
   ```

5. Note the PostgreSQL version on **both** sites:

   ```sh
   sudo -u gitlab-psql /opt/gitlab/embedded/bin/psql -h /var/opt/gitlab/postgresql -d gitlabhq_production -Atc "SHOW server_version_num;"
   ```

6. Check whether the target GitLab version changes the PostgreSQL major
   version
   ([versions per release](https://docs.gitlab.com/administration/package_information/postgresql_versions/)).
   If it does, or you plan to upgrade PostgreSQL, follow section 3 instead of
   section 2.

7. On **both** sites, opt out of
   [automatic PostgreSQL upgrades](https://docs.gitlab.com/omnibus/settings/database/).
   GitLab skips them for its own replication feature and for HA clusters. Do
   not expect it to detect a syncctl pair.

   ```sh
   sudo touch /etc/gitlab/disable-postgresql-upgrade
   ```

8. On the primary, make sure every
   [background migration](https://docs.gitlab.com/update/background_migrations/)
   has finished. On GitLab 18.9 and later:

   ```sh
   sudo gitlab-rake gitlab:background_migrations:list
   ```

   On GitLab 18.8 and earlier:

   ```sh
   sudo gitlab-rake gitlab:background_migrations:status
   ```

9. On the primary, create a
   [backup](https://docs.gitlab.com/administration/backup_restore/backup_gitlab/):

   ```sh
   sudo gitlab-backup create
   ```

10. The backup does **not** include configuration. Copy
    `/etc/gitlab/gitlab-secrets.json` and `/etc/gitlab/gitlab.rb` from both
    sites to a safe place off the servers. Without the secrets file, GitLab
    cannot decrypt encrypted database values.

11. On the primary, check that the replication settings are in
    `/etc/gitlab/gitlab.rb`, not only edited into files in the data
    directory. A new data directory or a reconfigure can drop manual edits to
    `pg_hba.conf`. See the `postgresql[...]` keys in
    [`test/e2e/docker-compose.yml`](../test/e2e/docker-compose.yml), including
    `custom_pg_hba_entries`. *Verify in a test environment first.*

12. Check both sites with syncctl:

    ```sh
    syncctl doctor -c config.yaml
    ```

    The `version:*` and `secrets:parity:*` checks must pass: they compare the
    GitLab version, the PostgreSQL major version and `gitlab-secrets.json` of
    both sites. Between the two upgrades, a failing `version:*` check is
    expected.

13. Check replication lag:

    ```sh
    syncctl pg status -c config.yaml
    ```

    On the primary, the standby should be `streaming` and `replay_lsn` should
    have reached `sent_lsn`:

    ```sh
    sudo -u gitlab-psql /opt/gitlab/embedded/bin/psql -h /var/opt/gitlab/postgresql -d gitlabhq_production -c "SELECT application_name, state, sent_lsn, replay_lsn FROM pg_stat_replication;"
    ```

14. Stop syncctl wherever `syncctl serve` runs. This example uses the
    [systemd unit](../deploy/syncctl.service). Stopping it matters: the
    primary fails health checks while it is upgraded, and with automatic
    failover enabled syncctl could promote the secondary.

    ```sh
    sudo systemctl stop syncctl
    ```

15. [Pause CI/CD pipelines and jobs](https://docs.gitlab.com/update/plan_your_upgrade/#pause-cicd-pipelines-and-jobs).

**From the first upgraded site until the last check passes, you have no safe
failover target.** The sites run different versions, or the secondary is
stopped or being re-based. Do not run `syncctl failover`. If the primary is
lost in this window, plan to restore from backup.

### Prepare the secondary (once)

Do this on the **secondary** before its first package upgrade.

1. In `/etc/gitlab/gitlab.rb`, turn off
   [automatic migrations](https://docs.gitlab.com/update/zero_downtime/):

   ```ruby
   gitlab_rails['auto_migrate'] = false
   ```

2. Stop the package upgrade from
   [running reconfigure by itself](https://docs.gitlab.com/update/zero_downtime/):

   ```sh
   sudo touch /etc/gitlab/skip-auto-reconfigure
   ```

3. Skip the
   [automatic pre-upgrade database backup](https://docs.gitlab.com/update/package/).
   The primary holds the same data.

   ```sh
   sudo touch /etc/gitlab/skip-auto-backup
   ```

Leave all three in place while the site is a secondary. **If you ever promote
it, remove them**: set `auto_migrate` back to `true` and delete both files.
The primary must **not** have `skip-auto-reconfigure` or
`auto_migrate = false`
([upgrade with downtime](https://docs.gitlab.com/update/with_downtime/)).

## 2. Upgrade without a PostgreSQL major change

Upgrade the **secondary first**. PostgreSQL recommends
[updating standbys first](https://www.postgresql.org/docs/current/warm-standby.html)
for minor releases. The secondary also runs no migrations.

The commands below are for Debian and Ubuntu. For other systems, see
[Upgrade with the Linux package](https://docs.gitlab.com/update/package/).
`<version>` is the same on both sites.

### Secondary

1. Stop the
   [application services](https://docs.gitlab.com/update/with_downtime/).
   Leave PostgreSQL running. Skip services you have disabled.

   ```sh
   sudo gitlab-ctl stop sidekiq
   ```

   ```sh
   sudo gitlab-ctl stop puma
   ```

2. Install the new version:

   ```sh
   sudo apt update
   ```

   ```sh
   sudo apt install gitlab-ce=<version>-ce.0
   ```

3. Reconfigure. Running this on a standby with `auto_migrate = false` is not
   documented or tested here. *Verify in a test environment first.*

   ```sh
   sudo gitlab-ctl reconfigure
   ```

4. Restart PostgreSQL so it runs the new
   [bundled version](https://docs.gitlab.com/omnibus/settings/database/):

   ```sh
   sudo gitlab-ctl restart postgresql
   ```

5. Stop `sidekiq` and `puma` again if reconfigure started them. They would run
   new code against the old database schema.

6. Run the `pg_stat_replication` query from section 1, step 13, on the
   primary. The standby must be `streaming` again. While it is away, its
   replication slot keeps WAL on the primary, so watch the primary's disk.

### Primary

1. Follow [Upgrade with the Linux package](https://docs.gitlab.com/update/package/).
   Install the same `<version>`:

   ```sh
   sudo apt update
   ```

   ```sh
   sudo apt install gitlab-ce=<version>-ce.0
   ```

2. Run the
   [health checks](https://docs.gitlab.com/update/plan_your_upgrade/#run-upgrade-health-checks):

   ```sh
   sudo gitlab-rake gitlab:check
   ```

   ```sh
   sudo gitlab-rake gitlab:doctor:secrets
   ```

### Verify the pair

1. Wait until replay lag is zero again (section 1, step 13). The migrations
   reach the secondary this way.

2. Start the secondary's application services again, if you run them there:

   ```sh
   sudo gitlab-ctl start puma
   ```

   ```sh
   sudo gitlab-ctl start sidekiq
   ```

3. Compare the GitLab and PostgreSQL versions on both sites (section 1, steps
   4 and 5).

4. Start syncctl. With `sync.read_only_secondary: true`, it applies its
   read-only measures to the secondary again when it starts.

   ```sh
   sudo systemctl start syncctl
   ```

5. Run doctor:

   ```sh
   syncctl doctor -c config.yaml
   ```

6. Unpause CI/CD.

## 3. Upgrade with a PostgreSQL major change

The Linux package may
[upgrade PostgreSQL automatically](https://docs.gitlab.com/administration/package_information/postgresql_versions/)
during a GitLab upgrade. Section 1, step 7, opts out so that you control when
it happens. A new primary cluster cannot feed the old standby. PostgreSQL's
docs say the simple way is to
[recreate the standby](https://www.postgresql.org/docs/current/pgupgrade.html)
after the upgrade.

1. Stop the secondary's PostgreSQL. Its data stays at the pre-upgrade state
   until you delete it in step 5.

   ```sh
   sudo gitlab-ctl stop postgresql
   ```

2. Upgrade GitLab on the **primary** as in section 2.

3. On the primary, upgrade PostgreSQL. This
   [needs downtime](https://docs.gitlab.com/omnibus/settings/database/). Check
   the version notes for whether your release needs `-V <major>`.

   ```sh
   sudo gitlab-ctl pg-upgrade
   ```

   Run the health checks from section 2. Do not go on until the primary works.

4. Install the same GitLab version on the **secondary**. Keep
   `disable-postgresql-upgrade` there; you do not run `pg-upgrade` on a
   standby.

   ```sh
   sudo apt update
   ```

   ```sh
   sudo apt install gitlab-ce=<version>-ce.0
   ```

   Whether the package installs cleanly while PostgreSQL is stopped is not
   documented. *Verify in a test environment first.*

5. Check that the bundled `pg_basebackup` has the new major version. It
   [cannot copy from a newer server](https://www.postgresql.org/docs/current/app-pgbasebackup.html).
   If it still shows the old major, stop here. How to switch the bundled
   binaries on a standby is not documented. *Verify in a test environment
   first.*

   ```sh
   /opt/gitlab/embedded/bin/pg_basebackup --version
   ```

6. Re-base the secondary. First make sure its PostgreSQL is still stopped:

   ```sh
   sudo gitlab-ctl stop postgresql
   ```

   > **Warning: this deletes the secondary's PostgreSQL data directory.** Run
   > it on the secondary only. Check the host name first. Until the copy
   > finishes, the secondary has no database at all.

   ```sh
   sudo rm -rf /var/opt/gitlab/postgresql/data
   ```

   `syncctl pg setup` does not delete anything. It refuses a directory that is
   not empty.

7. Run `pg setup` on the secondary, as the `gitlab-psql` user. That user needs
   to read the config, needs the environment variables the config refers to,
   and needs `/opt/gitlab/embedded/bin` on `PATH`. The
   [end-to-end test](../test/e2e/harness_test.go) runs it this way.

   ```sh
   syncctl pg setup -c config.yaml --secondary <name> --data-dir /var/opt/gitlab/postgresql/data
   ```

   The command creates the replication slot named in `slot_name`. A
   `pg_upgrade` does not carry the old slot over. If the command says the slot
   already exists, drop it on the primary with
   [`pg_drop_replication_slot`](https://www.postgresql.org/docs/current/functions-admin.html#FUNCTIONS-REPLICATION)
   and run step 6 and this step again.

8. Reconfigure the secondary. *Verify in a test environment first.*

   ```sh
   sudo gitlab-ctl reconfigure
   ```

9. Restart PostgreSQL:

   ```sh
   sudo gitlab-ctl restart postgresql
   ```

10. Confirm that it is a standby. The result must be `t`.

    ```sh
    sudo -u gitlab-psql /opt/gitlab/embedded/bin/psql -h /var/opt/gitlab/postgresql -d gitlabhq_production -Atc "SELECT pg_is_in_recovery();"
    ```

11. Finish with [Verify the pair](#verify-the-pair).

## 4. If something goes wrong

| Stage | Primary | Secondary | Way back |
|---|---|---|---|
| Before any upgrade | Old version | Old version, standby | Start syncctl again. |
| Section 2, secondary upgraded | Old version, serving | New version, standby | Fix the secondary. The primary is untouched. Going back on a standby is not documented; *verify in a test environment first*. |
| Primary upgrade failed or incomplete | Down or partly migrated | Has whatever migrations arrived over WAL | Fix forward, or roll back the primary. Do not promote the secondary. |
| Primary upgraded | New version | New version, standby | Only a rollback from backup. |
| Section 3, before step 6 | New version | Stopped, old data | The old secondary data is a stale pre-upgrade copy. Keep it until the primary is verified. |
| Section 3, after step 6 | New version | Empty or being copied | Repeat the copy. If `pg setup` fails, empty the directory again (same warning as step 6). |

Rolling back:

- GitLab supports
  [rolling back](https://docs.gitlab.com/update/package/downgrade/) only with a
  database backup made on the **exact same version and edition** you return
  to. You remove the package, install the old one and restore that backup.
  Changes made after the backup are lost. Follow that page; do not only
  install the older package.
- After `gitlab-ctl pg-upgrade`,
  [`revert-pg-upgrade`](https://docs.gitlab.com/omnibus/settings/database/)
  works only if your package still bundles the old PostgreSQL. It also returns
  the data to its state before the upgrade.
- After any rollback or revert of the primary, do not trust the old standby.
  Install the same version on the secondary and re-base it (section 3, steps 5
  to 10). The GitLab docs do not describe rollback with a standby attached.
  *Verify in a test environment first.*

## 5. Supported versions

The [end-to-end workflow](../.github/workflows/e2e.yml) runs nightly against:

| GitLab CE | Tested |
|---|---|
| Newest patch of the current minor release | Yes |
| Newest patch of the previous minor release | Yes |
| Anything older, and GitLab EE | No |

Both sites run the same image. It covers boot, seed, `doctor`, `pg setup`,
streaming replication and `sync`. Some rsync Git data checks are skipped as
[known failures](../test/e2e/known_failures.txt).

It does **not** cover GitLab or PostgreSQL upgrades, different versions on the
two sites, `failover`, or `adopt-as-secondary`.

## 6. Updating syncctl

syncctl is versioned separately from GitLab. You can update it without
upgrading GitLab, and the other way round. See the
[README](../README.md) for how to install it.
