// Package pgstate reads a site's PostgreSQL replication role over SSH with
// the Omnibus psql, using only standard PostgreSQL functions.
package pgstate

import (
	"context"
	"errors"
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
	// was never promoted, but also after pg_upgrade, which resets it.
	Timeline uint32
}

// hotStandbyOffDetail is PostgreSQL's DETAIL line for a server in recovery
// that accepts no connections because hot_standby is off. A standby sends it
// all the time, a primary while it replays WAL after a crash.
const hotStandbyOffDetail = "Hot standby mode is disabled"

// ErrHotStandbyOff says why the state of such a server cannot be read,
// and how to get there: the restart keeps the data and needs no primary.
var ErrHotStandbyOff = errors.New("it is in recovery with hot_standby off and rejects all connections, " +
	"so it may be a standby or a primary recovering from a crash: set postgresql['hot_standby'] = \"on\" " +
	"in /etc/gitlab/gitlab.rb there, run `sudo gitlab-ctl reconfigure` and `sudo gitlab-ctl restart postgresql`, then try again")

// ErrNotRunning says that no server listens on the socket.
var ErrNotRunning = errors.New("PostgreSQL is not running")

// isNotRunning looks at the reason as well: psql asks "Is the server running
// locally" after every failed connect, also when a busy server has no room
// for another connection.
func isNotRunning(message string) bool {
	const question = "\n\tIs the server running locally"
	return strings.Contains(message, ": No such file or directory"+question) ||
		strings.Contains(message, ": Connection refused"+question)
}

// IsHotStandbyOff reports whether a PostgreSQL message is that rejection.
func IsHotStandbyOff(message string) bool {
	return strings.Contains(message, hotStandbyOffDetail)
}

// diagnose returns why a failed query failed. Output discards stderr, so
// the same read-only command is run once more to collect it, in English
// whatever the remote locale is.
func diagnose(ctx context.Context, runner sshexec.Runner, host, cmd string, failed error) error {
	out, err := runner.CombinedOutput(ctx, host, "env LC_ALL=C "+cmd)
	msg := strings.TrimSpace(string(out))
	switch {
	case err == nil || msg == "":
		return failed
	case IsHotStandbyOff(msg):
		return fmt.Errorf("%w: %w", failed, ErrHotStandbyOff)
	case isNotRunning(msg):
		return fmt.Errorf("%w: %w: %s", failed, ErrNotRunning, msg)
	}
	const keep = 500
	if len(msg) > keep {
		msg = "..." + msg[len(msg)-keep:]
	}
	return fmt.Errorf("%w: %s", failed, msg)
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
	cmd := command(port)
	out, err := runner.Output(ctx, host, cmd)
	if err != nil {
		return State{}, fmt.Errorf("query PostgreSQL state on %s: %w", host, diagnose(ctx, runner, host, cmd, err))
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

// Under hidepid, pgrep finds no foreign process and says so with the same
// status as when there is none. PID 1 is then unreadable as well.
const processCmd = "if [ -r /proc/1/comm ]; then pgrep -u gitlab-psql -x %s >/dev/null; echo $?; " +
	"else echo hidden; fi"

// Programs to look for with ProcessRunning.
const (
	Server     = "postgres"
	BaseBackup = "pg_basebackup"
)

// ProcessRunning reports whether Omnibus' PostgreSQL account runs program on
// host. For the server that holds whatever port it listens on.
func ProcessRunning(ctx context.Context, runner sshexec.Runner, host, program string) (bool, error) {
	if err := sshexec.CheckHost(host); err != nil {
		return false, err
	}
	out, err := runner.Output(ctx, host, fmt.Sprintf(processCmd, program))
	if err != nil {
		return false, fmt.Errorf("look for a %s process on %s: %w", program, host, err)
	}
	switch s := strings.TrimSpace(string(out)); s {
	case "0":
		return true, nil
	case "1":
		return false, nil
	default:
		return false, fmt.Errorf("look for a %s process on %s: pgrep answered %q", program, host, s)
	}
}
