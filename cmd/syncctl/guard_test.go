package main

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/lknappich/syncctl/internal/config"
	pgreconciler "github.com/lknappich/syncctl/internal/reconciler/postgres"
	"github.com/lknappich/syncctl/internal/writeguard"
)

// Every reconciler that writes must refuse when the site cannot be shown to
// be a standby; here there is no connection to it at all.
func TestWritingReconcilersAreGuarded(t *testing.T) {
	for _, mode := range []string{"rsync", "fetch"} {
		cfg := &config.Config{
			Primary: config.SiteConfig{Name: "p", ExternalURL: "https://p.example.com", SSHHost: "p.example.com",
				Git:         config.GitStorage{Mode: mode, ReposPath: "/repos"},
				ObjectStore: config.ObjectStoreConfig{Backend: "fs", FSPaths: []string{"/uploads"}}},
			Secondaries: []config.SiteConfig{{Name: "s", ExternalURL: "https://s.example.com",
				Git: config.GitStorage{ReposPath: "/repos"}}},
		}
		recs, err := buildSiteReconcilers(t.Context(), cfg, &cfg.Secondaries[0], &pgreconciler.Reconciler{},
			true, writeguard.NewGate())
		if err != nil {
			t.Fatal(err)
		}
		refused := 0
		for _, r := range recs {
			if r.Name() != "git_rsync" && r.Name() != "git_fetch" && r.Name() != "fs_storage" {
				continue
			}
			res := r.Reconcile(t.Context())
			if res.OK || !strings.Contains(res.Detail, writeguard.ErrRefused.Error()) {
				t.Errorf("%s: %s ran unguarded: %+v", mode, r.Name(), res)
			}
			refused++
		}
		if refused != 2 {
			t.Errorf("%s: %d writing reconcilers found, want 2", mode, refused)
		}
		if mode == "fetch" {
			err := webhookTrigger(recs)(context.Background(), "a/b", "push")
			if !errors.Is(err, writeguard.ErrRefused) {
				t.Errorf("webhook trigger: %v, want a refusal", err)
			}
		}
	}
}
