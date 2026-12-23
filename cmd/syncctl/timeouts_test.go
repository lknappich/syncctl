package main

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/lknappich/syncctl/internal/config"
	"github.com/lknappich/syncctl/internal/doctor"
	"github.com/lknappich/syncctl/internal/sshexec"
)

type runnerFunc func(ctx context.Context, host, cmd string) ([]byte, error)

func (f runnerFunc) Output(ctx context.Context, host, cmd string) ([]byte, error) {
	return f(ctx, host, cmd)
}

func (f runnerFunc) CombinedOutput(ctx context.Context, host, cmd string) ([]byte, error) {
	return f(ctx, host, cmd)
}

func twoSecondaries() *config.Config {
	return &config.Config{
		Primary:     config.SiteConfig{Name: "p", SSHHost: "p.example"},
		Secondaries: []config.SiteConfig{{Name: "s1", SSHHost: "s1.example"}, {Name: "s2", SSHHost: "s2.example"}},
	}
}

// Every SSH call to a hung primary costs a full connect timeout, and the
// secondaries are checked after it.
func TestDoctorHasTimeForAHungPrimary(t *testing.T) {
	calls := 0
	doctor.RunWith(t.Context(), twoSecondaries(), runnerFunc(func(_ context.Context, host, _ string) ([]byte, error) {
		if host == "p.example" {
			calls++
		}
		return nil, errors.New("timed out")
	}), func(context.Context, string) (doctor.Pool, error) { return nil, errors.New("down") })

	if need := time.Duration(calls+1) * sshexec.ConnectTimeout; need > doctorTimeout {
		t.Errorf("%d calls to the primary need %v, doctor allows %v", calls, need, doctorTimeout)
	}
}

func TestDBKeyChecksEverySecondaryWhenOneHangs(t *testing.T) {
	old := dbkeyTimeout
	dbkeyTimeout = 100 * time.Millisecond
	t.Cleanup(func() { dbkeyTimeout = old })

	var out strings.Builder
	checkDBKeys(t.Context(), &out, twoSecondaries(), runnerFunc(func(ctx context.Context, host, _ string) ([]byte, error) {
		if host == "s1.example" {
			<-ctx.Done()
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return []byte("db_key_base: abc\n"), nil
	}))
	if !strings.Contains(out.String(), "checking s2 ... OK") {
		t.Errorf("output:\n%s", out.String())
	}
}
