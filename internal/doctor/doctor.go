// Package doctor runs prerequisite checks against both primary and
// secondary GitLab sites to verify that syncctl can orchestrate
// replication. It checks SSH connectivity, PostgreSQL reachability,
// replication user privileges, db_key_base presence, rsync/git availability,
// version and gitlab-secrets.json parity, and object storage access.
package doctor

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/lknappich/syncctl/internal/config"
	"github.com/lknappich/syncctl/internal/dbkey"
	"github.com/lknappich/syncctl/internal/secretsparity"
	"github.com/lknappich/syncctl/internal/shellquote"
	"github.com/lknappich/syncctl/internal/sshexec"
	"github.com/lknappich/syncctl/internal/versionparity"
)

// PoolFactory builds a *pgxpool.Pool from a DSN. Tests can inject a
// fake that returns an in-memory pool or an error. The default is the
// real pgxpool.New.
type PoolFactory func(ctx context.Context, dsn string) (Pool, error)

// Pool is the minimal subset of *pgxpool.Pool that doctor checks need.
type Pool interface {
	QueryRow(ctx context.Context, sql string, args ...any) Row
	Close()
}

// Row is the minimal subset of pgx.Row that doctor checks need.
type Row interface {
	Scan(dest ...any) error
}

// poolAdapter wraps a *pgxpool.Pool to satisfy the Pool interface.
type poolAdapter struct {
	*pgxpool.Pool
}

func (a *poolAdapter) QueryRow(ctx context.Context, sql string, args ...any) Row {
	return a.Pool.QueryRow(ctx, sql, args...)
}

type versionQuerier struct{ Pool }

func (q versionQuerier) QueryRow(ctx context.Context, sql string, args ...any) versionparity.Row {
	return q.Pool.QueryRow(ctx, sql, args...)
}

// Check represents a single prerequisite check.
type Check struct {
	Name     string
	Category string
	Status   string // "PASS", "FAIL", "WARN"
	Detail   string
}

// Result holds all checks and a summary.
type Result struct {
	Checks []Check
	Pass   int
	Fail   int
	Warn   int
}

// poolFactory is the active pool builder; defaults to pgxpool.New but
// can be replaced in tests via the unexported poolFactory variable.
var poolFactory PoolFactory = defaultPoolFactory

func defaultPoolFactory(ctx context.Context, dsn string) (Pool, error) {
	p, err := pgxpool.New(ctx, dsn)
	if err != nil {
		return nil, err
	}
	return &poolAdapter{Pool: p}, nil
}

// Run executes all doctor checks against the config and returns a result.
func Run(ctx context.Context, cfg *config.Config) *Result {
	return RunWith(ctx, cfg, sshexec.Default, poolFactory)
}

// RunWith is like Run but accepts an injectable SSH runner and pool
// factory (used by tests).
func RunWith(ctx context.Context, cfg *config.Config, runner sshexec.Runner, pf PoolFactory) *Result {
	r := &Result{}
	r.checks(ctx, cfg, runner, pf)
	for _, c := range r.Checks {
		switch c.Status {
		case "PASS":
			r.Pass++
		case "FAIL":
			r.Fail++
		case "WARN":
			r.Warn++
		}
	}
	return r
}

func (r *Result) add(c Check) { r.Checks = append(r.Checks, c) }

func (r *Result) checks(ctx context.Context, cfg *config.Config, runner sshexec.Runner, pf PoolFactory) {
	// --- SSH connectivity ---
	primarySSH := sshCheck(ctx, "primary", cfg.Primary.SSHHost, runner)
	r.add(primarySSH)

	// --- PostgreSQL: primary control connection ---
	primaryPG := pgControlCheck(ctx, "primary", cfg.Primary.Postgres, pf)
	r.add(primaryPG)

	// --- PostgreSQL: replication user exists and has REPLICATION ---
	r.add(pgReplicationRoleCheck(ctx, "primary", cfg.Primary.Postgres, pf))

	// --- PostgreSQL: primary has wal_level=replica ---
	r.add(pgWalLevelCheck(ctx, "primary", cfg.Primary.Postgres, pf))

	// --- PostgreSQL: max_wal_senders > 0 ---
	r.add(pgWalSendersCheck(ctx, "primary", cfg.Primary.Postgres, pf))

	// --- PostgreSQL: replication slots cannot retain unbounded WAL ---
	// Slots live on the primary but are named in the secondaries' config.
	slotConfigured := false
	for _, sc := range cfg.Secondaries {
		slotConfigured = slotConfigured || sc.Postgres.SlotName != ""
	}
	for _, c := range pgSlotWALChecks(ctx, "primary", cfg.Primary.Postgres, slotConfigured, pf) {
		r.add(c)
	}

	// --- db_key_base present on primary ---
	r.add(dbKeyPresentCheck(ctx, "primary", cfg.Primary.SSHHost, runner))

	// --- rsync available on primary ---
	r.add(rsyncCheck(ctx, "primary", cfg.Primary.SSHHost, runner))

	// --- git available on primary ---
	r.add(gitCheck(ctx, "primary", cfg.Primary.SSHHost, runner))

	// One primary pool serves the version comparison of every secondary.
	var primaryPool Pool
	var primaryPoolErr error
	if primaryPG.Status == "PASS" && len(cfg.Secondaries) > 0 {
		primaryPool, primaryPoolErr = pf(ctx, cfg.Primary.Postgres.DSN())
		if primaryPoolErr == nil {
			defer primaryPool.Close()
		}
	}

	// --- Per-secondary checks ---
	for _, sc := range cfg.Secondaries {
		label := "secondary:" + sc.Name

		// SSH.
		secondarySSH := sshCheck(ctx, label, sc.SSHHost, runner)
		r.add(secondarySSH)

		// PG control connection.
		secondaryPG := pgControlCheck(ctx, label, sc.Postgres, pf)
		r.add(secondaryPG)

		// PG is in recovery (should be a standby).
		r.add(pgInRecoveryCheck(ctx, label, sc.Postgres, pf))

		// db_key_base present.
		r.add(dbKeyPresentCheck(ctx, label, sc.SSHHost, runner))

		// db_key_base matches primary.
		if cfg.Primary.SSHHost != "" && sc.SSHHost != "" {
			r.add(dbKeyParityCheck(ctx, cfg.Primary.SSHHost, sc.SSHHost, sc.Name, runner))
		}

		// PostgreSQL major version matches primary.
		pgName := "version:postgres:" + sc.Name
		switch {
		case primaryPG.Status != "PASS":
			r.add(notChecked(pgName, "version", primaryPG.Name))
		case secondaryPG.Status != "PASS":
			r.add(notChecked(pgName, "version", secondaryPG.Name))
		case primaryPoolErr != nil:
			r.add(Check{Name: pgName, Category: "version",
				Status: "FAIL", Detail: fmt.Sprintf("primary: connect: %v", primaryPoolErr)})
		default:
			r.add(pgVersionParityCheck(ctx, pgName, primaryPool, sc.Postgres, pf))
		}

		// GitLab version and gitlab-secrets.json match primary.
		gitlabName := "version:gitlab:" + sc.Name
		secretsName := "secrets:parity:" + sc.Name
		switch {
		case primarySSH.Status != "PASS":
			r.add(notChecked(gitlabName, "version", primarySSH.Name))
			r.add(notChecked(secretsName, "secrets", primarySSH.Name))
		case secondarySSH.Status != "PASS":
			r.add(notChecked(gitlabName, "version", secondarySSH.Name))
			r.add(notChecked(secretsName, "secrets", secondarySSH.Name))
		default:
			res := versionparity.CompareGitLab(ctx, cfg.Primary.SSHHost, sc.SSHHost, runner)
			r.add(versionCheck(gitlabName, res))
			r.add(secretsParityCheck(ctx, secretsName, cfg.Primary.SSHHost, sc.SSHHost, runner))
		}

		// rsync available.
		r.add(rsyncCheck(ctx, label, sc.SSHHost, runner))

		// git available.
		r.add(gitCheck(ctx, label, sc.SSHHost, runner))

		// Repos path exists on secondary.
		if sc.Git.ReposPath != "" {
			r.add(pathExistsCheck(ctx, label, sc.SSHHost, sc.Git.ReposPath, "repos_path", runner))
		}
	}

	// --- Object storage (S3) ---
	if cfg.Primary.ObjectStore.Backend == "s3" && cfg.Primary.ObjectStore.S3 != nil {
		r.add(s3BucketCheck(ctx, "primary", cfg.Primary.ObjectStore.S3))
	}
}

// --- individual checks ---

func sshCheck(ctx context.Context, label, sshHost string, runner sshexec.Runner) Check {
	if sshHost == "" {
		return Check{Name: "ssh:" + label, Category: "connectivity",
			Status: "WARN", Detail: "ssh_host not configured (needed for rsync/fetch/failover)"}
	}
	out, err := runner.CombinedOutput(ctx, sshHost, "echo ok")
	if err != nil {
		return Check{Name: "ssh:" + label, Category: "connectivity",
			Status: "FAIL", Detail: fmt.Sprintf("ssh %s: %v: %s", sshHost, err, strings.TrimSpace(string(out)))}
	}
	return Check{Name: "ssh:" + label, Category: "connectivity",
		Status: "PASS", Detail: sshHost}
}

func pgControlCheck(ctx context.Context, label string, pg config.PostgresConfig, pf PoolFactory) Check {
	if pg.Host == "" {
		return Check{Name: "pg:" + label + ":control", Category: "postgres",
			Status: "FAIL", Detail: "postgres.host not configured"}
	}
	connCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	pool, err := pf(connCtx, pg.DSN())
	if err != nil {
		return Check{Name: "pg:" + label + ":control", Category: "postgres",
			Status: "FAIL", Detail: fmt.Sprintf("connect: %v", err)}
	}
	defer pool.Close()
	var version string
	err = pool.QueryRow(connCtx, "SELECT version()").Scan(&version)
	if err != nil {
		return Check{Name: "pg:" + label + ":control", Category: "postgres",
			Status: "FAIL", Detail: fmt.Sprintf("query version: %v", err)}
	}
	short := version
	if i := strings.Index(version, " ("); i > 0 {
		short = version[:i]
	}
	return Check{Name: "pg:" + label + ":control", Category: "postgres",
		Status: "PASS", Detail: short}
}

func pgReplicationRoleCheck(ctx context.Context, label string, pg config.PostgresConfig, pf PoolFactory) Check {
	connCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	pool, err := pf(connCtx, pg.DSN())
	if err != nil {
		return Check{Name: "pg:" + label + ":repl-role", Category: "postgres",
			Status: "FAIL", Detail: fmt.Sprintf("connect: %v", err)}
	}
	defer pool.Close()
	var hasRepl bool
	err = pool.QueryRow(connCtx,
		`SELECT rolreplication FROM pg_roles WHERE rolname = $1`,
		pg.ReplicationUser).Scan(&hasRepl)
	if err != nil {
		return Check{Name: "pg:" + label + ":repl-role", Category: "postgres",
			Status: "FAIL", Detail: fmt.Sprintf("role %s not found: %v", pg.ReplicationUser, err)}
	}
	if !hasRepl {
		return Check{Name: "pg:" + label + ":repl-role", Category: "postgres",
			Status: "FAIL", Detail: fmt.Sprintf("role %s exists but lacks REPLICATION privilege", pg.ReplicationUser)}
	}
	return Check{Name: "pg:" + label + ":repl-role", Category: "postgres",
		Status: "PASS", Detail: fmt.Sprintf("role %s has REPLICATION", pg.ReplicationUser)}
}

func pgWalLevelCheck(ctx context.Context, label string, pg config.PostgresConfig, pf PoolFactory) Check {
	connCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	pool, err := pf(connCtx, pg.DSN())
	if err != nil {
		return Check{Name: "pg:" + label + ":wal_level", Category: "postgres",
			Status: "FAIL", Detail: fmt.Sprintf("connect: %v", err)}
	}
	defer pool.Close()
	var level string
	err = pool.QueryRow(connCtx, "SHOW wal_level").Scan(&level)
	if err != nil {
		return Check{Name: "pg:" + label + ":wal_level", Category: "postgres",
			Status: "FAIL", Detail: fmt.Sprintf("query: %v", err)}
	}
	if level != "replica" && level != "logical" {
		return Check{Name: "pg:" + label + ":wal_level", Category: "postgres",
			Status: "FAIL", Detail: fmt.Sprintf("wal_level=%s, need replica or logical", level)}
	}
	return Check{Name: "pg:" + label + ":wal_level", Category: "postgres",
		Status: "PASS", Detail: "wal_level=" + level}
}

func pgWalSendersCheck(ctx context.Context, label string, pg config.PostgresConfig, pf PoolFactory) Check {
	connCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	pool, err := pf(connCtx, pg.DSN())
	if err != nil {
		return Check{Name: "pg:" + label + ":max_wal_senders", Category: "postgres",
			Status: "FAIL", Detail: fmt.Sprintf("connect: %v", err)}
	}
	defer pool.Close()
	var level string
	err = pool.QueryRow(connCtx, "SHOW max_wal_senders").Scan(&level)
	if err != nil {
		return Check{Name: "pg:" + label + ":max_wal_senders", Category: "postgres",
			Status: "FAIL", Detail: fmt.Sprintf("query: %v", err)}
	}
	if level == "0" {
		return Check{Name: "pg:" + label + ":max_wal_senders", Category: "postgres",
			Status: "FAIL", Detail: "max_wal_senders=0, must be > 0"}
	}
	return Check{Name: "pg:" + label + ":max_wal_senders", Category: "postgres",
		Status: "PASS", Detail: "max_wal_senders=" + level}
}

// slotWALQuery folds all physical slots into one string, one
// "name|active|wal_status|retained_bytes" line per slot, because Pool only
// exposes QueryRow. Slot names are restricted to [a-z0-9_], so '|' is a safe
// separator. wal_status and restart_lsn are NULL for a slot that has not
// reserved WAL yet. On a standby the marker slotsOnStandby is returned instead,
// since pg_current_wal_lsn() errors there.
const slotsOnStandby = "!standby"

const slotWALQuery = `SELECT CASE WHEN pg_is_in_recovery() THEN '` + slotsOnStandby + `' ELSE
	coalesce(string_agg(slot_name || '|' || active::text || '|' || coalesce(wal_status, '') || '|' ||
	coalesce(pg_wal_lsn_diff(pg_current_wal_lsn(), restart_lsn)::bigint::text, ''), E'\n' ORDER BY slot_name), '') END
	FROM pg_replication_slots WHERE slot_type = 'physical'`

// pgSQLStateUndefinedObject is raised by SHOW for an unknown setting.
const pgSQLStateUndefinedObject = "42704"

func humanBytes(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for m := n / unit; m >= unit; m /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(n)/float64(div), "KMGTPE"[exp])
}

// pgSlotWALChecks reports whether replication slots can fill the primary's
// disk. A stalled standby holding a slot retains WAL indefinitely unless
// max_slot_wal_keep_size caps it. slotConfigured covers a slot that syncctl
// will create but that does not exist yet.
func pgSlotWALChecks(ctx context.Context, label string, pg config.PostgresConfig, slotConfigured bool, pf PoolFactory) []Check {
	name := "pg:" + label + ":max_slot_wal_keep_size"
	slotsName := "pg:" + label + ":slots"
	connCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	pool, err := pf(connCtx, pg.DSN())
	if err != nil {
		return []Check{{Name: name, Category: "postgres",
			Status: "FAIL", Detail: fmt.Sprintf("connect: %v", err)}}
	}
	defer pool.Close()

	var keep string
	if err := pool.QueryRow(connCtx, "SHOW max_slot_wal_keep_size").Scan(&keep); err != nil {
		detail := fmt.Sprintf("query: %v", err)
		var pgErr *pgconn.PgError
		// The setting only exists on PostgreSQL 13 and later.
		if errors.As(err, &pgErr) && pgErr.Code == pgSQLStateUndefinedObject {
			detail += " (requires PostgreSQL 13+)"
		}
		return []Check{{Name: name, Category: "postgres", Status: "WARN", Detail: detail}}
	}

	var slots string
	slotsErr := pool.QueryRow(connCtx, slotWALQuery).Scan(&slots)
	onStandby := slotsErr == nil && slots == slotsOnStandby
	var slotLines []string
	if slotsErr == nil && !onStandby {
		slotLines = strings.Fields(slots)
	}

	var checks []Check
	hasSlots := slotConfigured || len(slotLines) > 0
	switch {
	case keep == "-1" && hasSlots:
		checks = append(checks, Check{Name: name, Category: "postgres", Status: "WARN",
			Detail: "max_slot_wal_keep_size=-1 (unlimited): a stalled standby can retain WAL until the primary's disk fills; " +
				"set a PostgreSQL max_slot_wal_keep_size limit sized below free WAL disk space"})
	case keep == "0" && hasSlots:
		checks = append(checks, Check{Name: name, Category: "postgres", Status: "WARN",
			Detail: "max_slot_wal_keep_size=0: slots keep no WAL beyond max_wal_size, so a briefly lagging standby loses its slot; " +
				"raise the PostgreSQL max_slot_wal_keep_size limit"})
	default:
		checks = append(checks, Check{Name: name, Category: "postgres",
			Status: "PASS", Detail: "max_slot_wal_keep_size=" + keep})
	}

	if slotsErr != nil {
		return append(checks, Check{Name: slotsName, Category: "postgres",
			Status: "WARN", Detail: fmt.Sprintf("query slots: %v", slotsErr)})
	}
	if onStandby {
		return append(checks, Check{Name: slotsName, Category: "postgres", Status: "WARN",
			Detail: "host is in recovery (standby?); slots cannot be inspected, check that the primary config points at the primary"})
	}
	var bad int
	for _, line := range slotLines {
		parts := strings.SplitN(line, "|", 4)
		if len(parts) != 4 {
			bad++
			continue
		}
		slot, active, status, retained := parts[0], parts[1] == "true", parts[2], parts[3]
		detail := "wal_status=" + status
		if status == "" {
			detail = "wal_status=unknown"
		}
		if n, err := strconv.ParseInt(retained, 10, 64); err == nil {
			detail += " retained=" + humanBytes(n)
		} else {
			detail += " retained=unknown"
		}
		st := "PASS"
		if !active {
			st = "WARN"
			detail += " inactive"
			if keep == "-1" {
				detail += " (stalled standby: WAL retention is unbounded)"
			}
		}
		switch status {
		case "unreserved":
			st = "WARN"
			detail += " (WAL is about to be removed; the standby may lose the slot)"
		case "lost":
			st = "WARN"
			detail += " (required WAL was removed; re-bootstrap the standby)"
		}
		checks = append(checks, Check{Name: "pg:" + label + ":slot:" + slot, Category: "postgres",
			Status: st, Detail: detail})
	}
	if bad > 0 {
		checks = append(checks, Check{Name: slotsName, Category: "postgres", Status: "WARN",
			Detail: fmt.Sprintf("%d slot row(s) could not be parsed", bad)})
	}
	return checks
}

func pgInRecoveryCheck(ctx context.Context, label string, pg config.PostgresConfig, pf PoolFactory) Check {
	connCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	pool, err := pf(connCtx, pg.DSN())
	if err != nil {
		if c, ok := hotStandbyOffCheck(label, err); ok {
			return c
		}
		return Check{Name: "pg:" + label + ":in_recovery", Category: "postgres",
			Status: "WARN", Detail: fmt.Sprintf("connect: %v (expected if not yet bootstrapped)", err)}
	}
	defer pool.Close()
	var inRecovery bool
	err = pool.QueryRow(connCtx, "SELECT pg_is_in_recovery()").Scan(&inRecovery)
	if err != nil {
		if c, ok := hotStandbyOffCheck(label, err); ok {
			return c
		}
		return Check{Name: "pg:" + label + ":in_recovery", Category: "postgres",
			Status: "WARN", Detail: fmt.Sprintf("query: %v (expected if not yet bootstrapped)", err)}
	}
	if !inRecovery {
		return Check{Name: "pg:" + label + ":in_recovery", Category: "postgres",
			Status: "WARN", Detail: "secondary PG is NOT in recovery mode (run `syncctl pg setup` first)"}
	}
	return Check{Name: "pg:" + label + ":in_recovery", Category: "postgres",
		Status: "PASS", Detail: "in recovery (standby)"}
}

func dbKeyPresentCheck(ctx context.Context, label, sshHost string, runner sshexec.Runner) Check {
	if sshHost == "" {
		return Check{Name: "dbkey:" + label, Category: "dbkey",
			Status: "WARN", Detail: "ssh_host not configured"}
	}
	out, err := runner.CombinedOutput(ctx, sshHost, dbKeyPresentCmd)
	if err != nil {
		return Check{Name: "dbkey:" + label, Category: "dbkey",
			Status: "FAIL", Detail: fmt.Sprintf("ssh: %v", err)}
	}
	count := strings.TrimSpace(string(out))
	lines := strings.Split(count, "\n")
	count = strings.TrimSpace(lines[len(lines)-1])
	if count == "0" {
		return Check{Name: "dbkey:" + label, Category: "dbkey",
			Status: "FAIL", Detail: "db_key_base not found in secrets.yml or gitlab.rb"}
	}
	return Check{Name: "dbkey:" + label, Category: "dbkey",
		Status: "PASS", Detail: "present in secrets.yml or gitlab.rb"}
}

// dbKeyPresentCmd counts db_key_base occurrences, trying the Omnibus
// generated secrets.yml first and falling back to an explicit setting in
// gitlab.rb.
//
// The gitlab.rb branch used to be missing: both alternatives read
// secrets.yml, the second being the first without sudo. The failure
// message named gitlab.rb anyway, so an operator who sets db_key_base
// there was told syncctl had checked a file it never opened. This
// mirrors the fallback dbkey.tryFetchKey already performs, so `doctor`
// and the `dbkey` command it pre-flights now agree on where the key can
// live.
const dbKeyPresentCmd = "sudo grep -c 'db_key_base' /var/opt/gitlab/gitlab-rails/etc/secrets.yml 2>/dev/null || " +
	"grep -c 'db_key_base' /var/opt/gitlab/gitlab-rails/etc/secrets.yml 2>/dev/null || " +
	"sudo grep -c \"gitlab_rails\\['db_key_base'\\]\" /etc/gitlab/gitlab.rb 2>/dev/null || " +
	"grep -c \"gitlab_rails\\['db_key_base'\\]\" /etc/gitlab/gitlab.rb 2>/dev/null || echo 0"

func dbKeyParityCheck(ctx context.Context, primarySSH, secondarySSH, secondaryName string, runner sshexec.Runner) Check {
	err := dbkey.CheckWithRunner(ctx, primarySSH, secondarySSH, runner)
	if err != nil {
		return Check{Name: "dbkey:parity:" + secondaryName, Category: "dbkey",
			Status: "FAIL", Detail: err.Error()}
	}
	return Check{Name: "dbkey:parity:" + secondaryName, Category: "dbkey",
		Status: "PASS", Detail: "primary and secondary match"}
}

// notChecked stays non-OK without repeating the error that the named check
// already reports.
func notChecked(name, category, cause string) Check {
	return Check{Name: name, Category: category,
		Status: "WARN", Detail: "not checked: see " + cause}
}

func pgVersionParityCheck(ctx context.Context, name string, primary Pool, secondary config.PostgresConfig, pf PoolFactory) Check {
	connCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	pool, err := pf(connCtx, secondary.DSN())
	if err != nil {
		return Check{Name: name, Category: "version",
			Status: "FAIL", Detail: fmt.Sprintf("secondary: connect: %v", err)}
	}
	defer pool.Close()
	return versionCheck(name, versionparity.ComparePostgres(connCtx, versionQuerier{primary}, versionQuerier{pool}))
}

func versionCheck(name string, res versionparity.Result) Check {
	status := "FAIL"
	switch res.Status {
	case versionparity.StatusOK:
		status = "PASS"
	case versionparity.StatusWarn:
		status = "WARN"
	}
	return Check{Name: name, Category: "version", Status: status, Detail: res.Message}
}

func secretsParityCheck(ctx context.Context, name, primarySSH, secondarySSH string, runner sshexec.Runner) Check {
	res, err := secretsparity.Compare(ctx, runner, primarySSH, secondarySSH)
	if err != nil {
		return Check{Name: name, Category: "secrets", Status: "FAIL",
			Detail: fmt.Sprintf("cannot compare (host A = primary, host B = secondary): %v", err)}
	}
	if res.Equal() {
		return Check{Name: name, Category: "secrets",
			Status: "PASS", Detail: "gitlab-secrets.json matches"}
	}
	var diffs []string
	for _, d := range []struct {
		label string
		keys  []string
	}{{"differ", res.Differ}, {"only on primary", res.OnlyA}, {"only on secondary", res.OnlyB}} {
		if len(d.keys) > 0 {
			diffs = append(diffs, d.label+": "+strings.Join(d.keys, ", "))
		}
	}
	return Check{Name: name, Category: "secrets", Status: "FAIL",
		Detail: "gitlab-secrets.json mismatch: " + strings.Join(diffs, "; ")}
}

func rsyncCheck(ctx context.Context, label, sshHost string, runner sshexec.Runner) Check {
	return remoteBinaryCheck(ctx, label, "rsync", sshHost, "rsync --version", runner)
}

func gitCheck(ctx context.Context, label, sshHost string, runner sshexec.Runner) Check {
	return remoteBinaryCheck(ctx, label, "git", sshHost, "git --version", runner)
}

func remoteBinaryCheck(ctx context.Context, label, bin, sshHost, cmd string, runner sshexec.Runner) Check {
	if sshHost == "" {
		return Check{Name: bin + ":" + label, Category: "tools",
			Status: "WARN", Detail: "ssh_host not configured"}
	}
	out, err := runner.CombinedOutput(ctx, sshHost, cmd)
	if err != nil {
		return Check{Name: bin + ":" + label, Category: "tools",
			Status: "FAIL", Detail: fmt.Sprintf("%s not found: %v", bin, err)}
	}
	version := strings.TrimSpace(string(out))
	if idx := strings.IndexAny(version, "\n"); idx > 0 {
		version = version[:idx]
	}
	return Check{Name: bin + ":" + label, Category: "tools",
		Status: "PASS", Detail: version}
}

func pathExistsCheck(ctx context.Context, label, sshHost, path, pathName string, runner sshexec.Runner) Check {
	if sshHost == "" {
		return Check{Name: "path:" + label + ":" + pathName, Category: "filesystem",
			Status: "WARN", Detail: "ssh_host not configured"}
	}
	_, err := runner.CombinedOutput(ctx, sshHost, "test -d "+shellquote.Quote(path))
	if err != nil {
		return Check{Name: "path:" + label + ":" + pathName, Category: "filesystem",
			Status: "WARN", Detail: fmt.Sprintf("%s does not exist yet (will be created on first sync)", path)}
	}
	return Check{Name: "path:" + label + ":" + pathName, Category: "filesystem",
		Status: "PASS", Detail: path}
}

func s3BucketCheck(ctx context.Context, label string, s3 *config.S3Config) Check {
	// We can't easily check S3 without the SDK here; just validate config.
	if s3.PrimaryBucket == "" {
		return Check{Name: "s3:" + label, Category: "storage",
			Status: "FAIL", Detail: "primary_bucket not set"}
	}
	if s3.ReplicaBucket == "" {
		return Check{Name: "s3:" + label, Category: "storage",
			Status: "FAIL", Detail: "replica_bucket not set"}
	}
	if s3.AccessKey == "" || s3.SecretKey == "" {
		return Check{Name: "s3:" + label, Category: "storage",
			Status: "FAIL", Detail: "access_key/secret_key empty (check env vars)"}
	}
	return Check{Name: "s3:" + label, Category: "storage",
		Status: "PASS", Detail: fmt.Sprintf("primary=%s replica=%s", s3.PrimaryBucket, s3.ReplicaBucket)}
}

// Print writes the result to the provided writer in a readable table.
func (r *Result) Print() {
	fmt.Printf("\n%-40s %-12s %-10s %s\n", "CHECK", "CATEGORY", "STATUS", "DETAIL")
	fmt.Println(strings.Repeat("-", 100))
	for _, c := range r.Checks {
		fmt.Printf("%-40s %-12s %-10s %s\n", c.Name, c.Category, c.Status, c.Detail)
	}
	fmt.Println(strings.Repeat("-", 100))
	fmt.Printf("\nSummary: %d PASS, %d WARN, %d FAIL\n", r.Pass, r.Warn, r.Fail)
	if r.Fail > 0 {
		fmt.Println("\nFix the FAIL items above before proceeding.")
	} else if r.Warn > 0 {
		fmt.Println("\nWARN items may be expected if you haven't bootstrapped yet.")
	} else {
		fmt.Println("\nAll checks passed. Ready to sync!")
	}
}
