package pgstate

import (
	"context"
	"errors"
	"strings"
	"testing"
)

type fakeRunner struct {
	out  string
	err  error
	diag string // what CombinedOutput adds, as ssh's stderr would
	cmds []string
}

func (f *fakeRunner) Output(_ context.Context, _, cmd string) ([]byte, error) {
	f.cmds = append(f.cmds, cmd)
	return []byte(f.out), f.err
}

func (f *fakeRunner) CombinedOutput(_ context.Context, _, cmd string) ([]byte, error) {
	f.cmds = append(f.cmds, cmd)
	return []byte(f.out + f.diag), f.err
}

func TestQuery(t *testing.T) {
	for _, tc := range []struct {
		out     string
		want    State
		wantErr bool
	}{
		{out: "standby\n", want: State{InRecovery: true}},
		{out: "00000002\n", want: State{Timeline: 2}},
		{out: "0000001A\n", want: State{Timeline: 26}},
		{out: "00000001\n", want: State{Timeline: 1}},
		{out: "", wantErr: true},
		{out: "t", wantErr: true},
		{out: "00000000", wantErr: true},
	} {
		got, err := Query(context.Background(), &fakeRunner{out: tc.out}, "s:22", 5432)
		if (err != nil) != tc.wantErr || got != tc.want {
			t.Errorf("%q: got %+v, %v; want %+v, error %t", tc.out, got, err, tc.want, tc.wantErr)
		}
	}
}

func TestQueryReportsSSHFailure(t *testing.T) {
	_, err := Query(context.Background(), &fakeRunner{err: errors.New("refused")}, "s:22", 5432)
	if err == nil || !strings.Contains(err.Error(), "refused") {
		t.Fatalf("err = %v", err)
	}
}

// SECURITY.md allows exactly this command line.
func TestCommand(t *testing.T) {
	const want = `sudo -u gitlab-psql /opt/gitlab/embedded/bin/psql -X -h /var/opt/gitlab/postgresql -p 5433 -d postgres -Atc 'SELECT CASE WHEN pg_is_in_recovery() THEN '\''standby'\'' ELSE substring(pg_walfile_name(pg_current_wal_lsn()) for 8) END'`
	f := &fakeRunner{out: "standby"}
	if _, err := Query(context.Background(), f, "s:22", 5433); err != nil {
		t.Fatal(err)
	}
	if len(f.cmds) != 1 || f.cmds[0] != want {
		t.Fatalf("commands = %q\nwant %q", f.cmds, want)
	}
}

func TestQueryDefaultsPort(t *testing.T) {
	f := &fakeRunner{out: "standby"}
	if _, err := Query(context.Background(), f, "s:22", 0); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(f.cmds[0], "-p 5432 ") {
		t.Fatalf("command %q", f.cmds[0])
	}
}

func TestQueryKeepsTheCauseFromStderr(t *testing.T) {
	f := &fakeRunner{err: errors.New("ssh exited with status 2"), diag: "sudo: a password is required\n"}
	_, err := Query(context.Background(), f, "s:22", 5432)
	if err == nil || !strings.Contains(err.Error(), "sudo: a password is required") {
		t.Fatalf("err = %v, want the remote message", err)
	}
	if errors.Is(err, ErrHotStandbyOff) {
		t.Errorf("err = %v, must not blame hot_standby", err)
	}
	if len(f.cmds) != 2 || strings.TrimPrefix(f.cmds[1], "env LC_ALL=C ") != f.cmds[0] {
		t.Errorf("commands = %q, want the same sudoers-allowed command twice", f.cmds)
	}
}

// psql asks "Is the server running locally" whenever connect fails, also
// when a busy server has no room for another connection.
func TestQueryTellsAStoppedServerFromOneThatCannotBeReached(t *testing.T) {
	for cause, stopped := range map[string]bool{
		"No such file or directory":        true,
		"Connection refused":               true,
		"Permission denied":                false,
		"Resource temporarily unavailable": false,
	} {
		f := &fakeRunner{err: errors.New("ssh exited with status 2"), diag: "psql: error: connection to server on socket " +
			"\"/var/opt/gitlab/postgresql/.s.PGSQL.5432\" failed: " + cause +
			"\n\tIs the server running locally and accepting connections on that socket?\n"}
		_, err := Query(context.Background(), f, "s:22", 5432)
		if errors.Is(err, ErrNotRunning) != stopped || err == nil || !strings.Contains(err.Error(), cause) {
			t.Errorf("%s: err = %v, want not running = %t", cause, err, stopped)
		}
	}
	// A missing psql is no proof either.
	f := &fakeRunner{err: errors.New("ssh exited with status 1"),
		diag: "sudo: /opt/gitlab/embedded/bin/psql: No such file or directory"}
	if _, err := Query(context.Background(), f, "s:22", 5432); errors.Is(err, ErrNotRunning) {
		t.Errorf("err = %v, want unknown", err)
	}
}

func TestQueryNamesHotStandbyOff(t *testing.T) {
	f := &fakeRunner{err: errors.New("ssh exited with status 2"), diag: "psql: error: connection to server on socket " +
		"\"/var/opt/gitlab/postgresql/.s.PGSQL.5432\" failed: FATAL:  the database system is not accepting connections\n" +
		"DETAIL:  Hot standby mode is disabled.\n"}
	_, err := Query(context.Background(), f, "s:22", 5432)
	if !errors.Is(err, ErrHotStandbyOff) {
		t.Fatalf("err = %v, want ErrHotStandbyOff", err)
	}
	for _, want := range []string{"postgresql['hot_standby'] = \"on\"", "gitlab-ctl reconfigure", "gitlab-ctl restart postgresql"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("err = %v, want it to mention %q", err, want)
		}
	}
}
