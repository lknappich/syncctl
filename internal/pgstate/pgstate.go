// Package pgstate reads a site's PostgreSQL replication role over SSH with
// the Omnibus psql, using only standard PostgreSQL functions.
package pgstate

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	"github.com/lknappich/syncctl/internal/shellquote"
	"github.com/lknappich/syncctl/internal/sshexec"
)

// State is a running server's replication role.
type State struct {
	InRecovery bool
	// Timeline is only known outside recovery. It is 1 on a cluster that
	// was never promoted.
	Timeline uint32
}

// One column and no commas or wildcards, so the sudoers rule can name the
// exact command line.
const stateSQL = "SELECT CASE WHEN pg_is_in_recovery() THEN 'standby' " +
	"ELSE substring(pg_walfile_name(pg_current_wal_lsn()) for 8) END"

func command(port int) string {
	if port == 0 {
		port = 5432
	}
	return fmt.Sprintf("sudo -u gitlab-psql /opt/gitlab/embedded/bin/psql -X "+
		"-h /var/opt/gitlab/postgresql -p %d -d postgres -Atc %s", port, shellquote.Quote(stateSQL))
}

// Query reports the replication role of the server on host. It fails when
// PostgreSQL is not running.
func Query(ctx context.Context, runner sshexec.Runner, host string, port int) (State, error) {
	if err := sshexec.CheckHost(host); err != nil {
		return State{}, err
	}
	out, err := runner.Output(ctx, host, command(port))
	if err != nil {
		return State{}, fmt.Errorf("query PostgreSQL state on %s: %w", host, err)
	}
	s := strings.TrimSpace(string(out))
	if s == "standby" {
		return State{InRecovery: true}, nil
	}
	tli, err := strconv.ParseUint(s, 16, 32)
	if err != nil || len(s) != 8 || tli == 0 {
		return State{}, fmt.Errorf("query PostgreSQL state on %s: unexpected output %q", host, s)
	}
	return State{Timeline: uint32(tli)}, nil
}
