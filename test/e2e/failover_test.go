//go:build e2e

package e2e

import (
	"context"
	"strings"
	"testing"
	"time"
)

// failoverDrill loses the primary and fails over to the secondary.
//
// gl-b runs only PostgreSQL and sshd, so this proves the database side of the
// promotion and that the gitlab-ctl and sudo calls succeed there. It does not
// prove that a full application starts on the promoted site.
func failoverDrill(t *testing.T, ctx context.Context, step func(string, bool, func(*testing.T))) {
	const writeSQL = "CREATE TABLE IF NOT EXISTS syncctl_e2e_drill (at timestamptz); " +
		"INSERT INTO syncctl_e2e_drill VALUES (now())"
	// Unchanged values mean PostgreSQL was neither restarted nor promoted
	// again.
	const identitySQL = "SELECT pg_postmaster_start_time()::text || ' ' || " +
		"substring(pg_walfile_name(pg_current_wal_lsn()) for 8)"

	failover := func(extra ...string) (string, error) {
		ctx, cancel := context.WithTimeout(ctx, stepTimeout)
		defer cancel()
		return syncctl(ctx, "syncctl", append([]string{"failover", "--secondary", secondary, "--yes"}, extra...)...)
	}
	mustWrite := func(t *testing.T) {
		t.Helper()
		if out, err := psql(ctx, secondary, writeSQL); err != nil {
			t.Fatalf("write on %s: %v\n%s", secondary, err, out)
		}
	}
	identity := func(t *testing.T) string {
		t.Helper()
		out, err := psql(ctx, secondary, identitySQL)
		if err != nil {
			t.Fatalf("identity of %s: %v\n%s", secondary, err, out)
		}
		return out
	}

	step("failover_primary_lost", true, func(t *testing.T) {
		if out, err := psql(ctx, secondary, writeSQL); err == nil {
			t.Fatalf("the standby accepted a write before the failover:\n%s", out)
		}
		mustRun(t, ctx, "docker", "stop", "-t", "60", primary)
	})

	step("failover_promotes", true, func(t *testing.T) {
		start := time.Now()
		out, err := failover()
		t.Logf("failover (%s):\n%s", time.Since(start), out)
		if err != nil {
			t.Fatalf("failover: %v", err)
		}
		mustWrite(t)
	})

	step("failover_rerun_refused_without_resume", false, func(t *testing.T) {
		before := identity(t)
		out, err := failover()
		t.Logf("second failover:\n%s", out)
		if err == nil || !strings.Contains(out, "--resume") {
			t.Fatalf("a writable secondary must be refused and --resume named; err = %v", err)
		}
		if after := identity(t); after != before {
			t.Fatalf("PostgreSQL changed: %q, then %q", before, after)
		}
		mustWrite(t)
	})

	step("failover_resume_is_safe", false, func(t *testing.T) {
		before := identity(t)
		out, err := failover("--resume")
		t.Logf("failover --resume:\n%s", out)
		if err != nil {
			t.Fatalf("failover --resume: %v", err)
		}
		if after := identity(t); after != before {
			t.Fatalf("PostgreSQL changed: %q, then %q", before, after)
		}
		mustWrite(t)
	})
}
