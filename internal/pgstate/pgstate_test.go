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
	cmds []string
}

func (f *fakeRunner) Output(_ context.Context, _, cmd string) ([]byte, error) {
	f.cmds = append(f.cmds, cmd)
	return []byte(f.out), f.err
}

func (f *fakeRunner) CombinedOutput(ctx context.Context, host, cmd string) ([]byte, error) {
	return f.Output(ctx, host, cmd)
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
