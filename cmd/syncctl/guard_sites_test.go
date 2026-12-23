package main

import (
	"context"
	"net"
	"strconv"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgproto3"

	"github.com/lknappich/syncctl/internal/config"
	pgreconciler "github.com/lknappich/syncctl/internal/reconciler/postgres"
	"github.com/lknappich/syncctl/internal/writeguard"
)

type recoveryRow struct{ inRecovery bool }

func (r recoveryRow) Scan(dest ...any) error {
	*dest[0].(*bool) = r.inRecovery
	return nil
}

type recoveryPool struct{ inRecovery bool }

func (p recoveryPool) QueryRow(context.Context, string, ...any) pgx.Row {
	return recoveryRow(p)
}

func (recoveryPool) Close() {}

func replicaConfig(mode string, ports ...int) *config.Config {
	cfg := &config.Config{
		Primary: config.SiteConfig{Name: "p", ExternalURL: "https://p.example.com", SSHHost: "p.example.com",
			Git:         config.GitStorage{Mode: mode, ReposPath: "/repos"},
			ObjectStore: config.ObjectStoreConfig{Backend: "fs", FSPaths: []string{"/uploads"}}},
	}
	for i, port := range ports {
		cfg.Secondaries = append(cfg.Secondaries, config.SiteConfig{
			Name: "s" + strconv.Itoa(i+1), ExternalURL: "https://s.example.com",
			Git:      config.GitStorage{ReposPath: "/repos"},
			Postgres: config.PostgresConfig{Host: "127.0.0.1", Port: port, User: "u", DB: "d", SSLMode: "disable"},
		})
	}
	return cfg
}

// writing returns the reconcilers of every secondary that write the local disk.
func writing(t *testing.T, cfg *config.Config, pgRec *pgreconciler.Reconciler) map[string]func() (bool, string) {
	t.Helper()
	out := map[string]func() (bool, string){}
	for i := range cfg.Secondaries {
		recs, err := buildSiteReconcilers(t.Context(), cfg, &cfg.Secondaries[i], pgRec, true, writeguard.NewGate())
		if err != nil {
			t.Fatal(err)
		}
		for _, r := range recs {
			if n, _, _ := strings.Cut(r.Name(), "@"); n == "git_rsync" || n == "git_fetch" || n == "fs_storage" {
				out[r.Name()] = func() (bool, string) {
					res := r.Reconcile(t.Context())
					return res.OK, res.Detail
				}
			}
		}
		if f := webhookTrigger(recs); cfg.Primary.Git.Mode == "fetch" {
			out["webhook@"+cfg.Secondaries[i].Name] = func() (bool, string) {
				if err := f(context.Background(), "a/b", "push"); err != nil {
					return false, err.Error()
				}
				return true, ""
			}
		}
	}
	return out
}

// All of them write the local disk, and syncctl does not know which entry of
// the config that is: one promoted secondary stops the writes of every entry.
func TestNoWriteWhileAnySecondaryIsNotAStandby(t *testing.T) {
	for _, mode := range []string{"rsync", "fetch"} {
		cfg := replicaConfig(mode, 5001, 5002)
		pgRec, err := pgreconciler.NewWithFactory(t.Context(), cfg,
			func(_ context.Context, dsn string) (pgreconciler.Pool, error) {
				return recoveryPool{inRecovery: !strings.Contains(dsn, "5001")}, nil
			})
		if err != nil {
			t.Fatal(err)
		}
		recs := writing(t, cfg, pgRec)
		if want := map[string]int{"rsync": 4, "fetch": 6}[mode]; len(recs) != want {
			t.Fatalf("%s: %d writers, want %d", mode, len(recs), want)
		}
		for name, run := range recs {
			if ok, detail := run(); ok || !strings.Contains(detail, "secondary s1 is not in recovery") {
				t.Errorf("%s: %s: ok=%t %q", mode, name, ok, detail)
			}
		}
	}
}

// rejectingStandby answers every connection as PostgreSQL does with
// hot_standby off.
func rejectingStandby(t *testing.T, detail string) int {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	go func() {
		for {
			conn, err := l.Accept()
			if err != nil {
				return
			}
			go func() {
				defer func() { _ = conn.Close() }()
				backend := pgproto3.NewBackend(conn, conn)
				if _, err := backend.ReceiveStartupMessage(); err != nil {
					return
				}
				backend.Send(&pgproto3.ErrorResponse{Severity: "FATAL", Code: "57P03",
					Message: "the database system is not accepting connections", Detail: detail})
				_ = backend.Flush()
			}()
		}
	}()
	return l.Addr().(*net.TCPAddr).Port
}

// A primary replaying WAL after a crash rejects connections with the same
// words as a standby with hot_standby off, so they prove nothing.
func TestRejectedConnectionIsNotTakenForAStandby(t *testing.T) {
	for detail, hint := range map[string]string{
		"Hot standby mode is disabled.":                       "postgresql['hot_standby'] = \"on\"",
		"Consistent recovery state has not been yet reached.": "not accepting connections",
	} {
		cfg := replicaConfig("rsync", rejectingStandby(t, detail))
		cfg.Primary.Postgres = cfg.Secondaries[0].Postgres
		pgRec, err := pgreconciler.New(t.Context(), cfg)
		if err != nil {
			t.Fatal(err)
		}
		defer pgRec.Close()
		inRecovery, err := standbyState(pgRec, "s1")(t.Context())
		if inRecovery || err == nil || !strings.Contains(err.Error(), hint) {
			t.Errorf("%q: inRecovery=%t err=%v, want an error with %q", detail, inRecovery, err, hint)
		}
	}
}
