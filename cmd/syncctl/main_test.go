package main

import (
	"bytes"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/lknappich/syncctl/internal/config"
	pgreconciler "github.com/lknappich/syncctl/internal/reconciler/postgres"
	"github.com/lknappich/syncctl/internal/writeguard"
)

func TestVersionCmd(t *testing.T) {
	cmd := newRootCmd()
	cmd.SetArgs([]string{"version"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("version: %v", err)
	}
}

func TestRootHelp(t *testing.T) {
	cmd := newRootCmd()
	cmd.SetArgs([]string{"--help"})
	out := &bytes.Buffer{}
	cmd.SetOut(out)
	cmd.SetErr(out)
	if err := cmd.Execute(); err != nil {
		t.Fatalf("help: %v", err)
	}
	if !strings.Contains(out.String(), "syncctl") {
		t.Errorf("expected 'syncctl' in help: %s", out.String())
	}
	if !strings.Contains(out.String(), "version") {
		t.Errorf("expected 'version' subcommand in help: %s", out.String())
	}
}

func TestConfigValidateCmd(t *testing.T) {
	t.Setenv("PG_REPL_PASSWORD", "replpass")
	t.Setenv("PG_CTRL_PASSWORD", "ctrlpass")
	t.Setenv("S3_AK", "AKIAEXAMPLE")
	t.Setenv("S3_SK", "secretexample")
	t.Setenv("SEC_REPL_PASSWORD", "secpass")

	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	yaml := `
primary:
  name: p
  external_url: https://p.example.com
  postgres:
    host: h
    port: 5432
    db: d
    user: u
    password: ${PG_CTRL_PASSWORD}
    replication_user: ru
    replication_password: ${PG_REPL_PASSWORD}
    sslmode: require
  git:
    mode: rsync
    repos_path: /repos
    hashed_storage: true
  object_storage:
    backend: s3
    s3:
      region: us-east-1
      primary_bucket: p
      replica_bucket: r
      access_key: ${S3_AK}
      secret_key: ${S3_SK}
  ssh_host: p:22
secondaries:
  - name: s
    external_url: https://s.example.com
    postgres:
      host: h2
      port: 5432
      db: d
      user: u
      password: ${PG_CTRL_PASSWORD}
      replication_user: ru
      replication_password: ${SEC_REPL_PASSWORD}
      sslmode: require
    git:
      mode: rsync
      repos_path: /repos
      hashed_storage: true
    ssh_host: s:22
`
	if err := os.WriteFile(cfgPath, []byte(yaml), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}

	cmd := newRootCmd()
	cmd.SetArgs([]string{"config-validate", "--config", cfgPath})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("config validate: %v", err)
	}
}

func TestConfigValidateCmdMissingFile(t *testing.T) {
	cmd := newRootCmd()
	cmd.SetArgs([]string{"config-validate", "--config", "/nonexistent/path.yaml"})
	out := &bytes.Buffer{}
	cmd.SetOut(out)
	cmd.SetErr(out)
	err := cmd.Execute()
	if err == nil {
		t.Fatal("expected error for missing config file")
	}
}

func TestNewRootCmdHasSubcommands(t *testing.T) {
	cmd := newRootCmd()
	subs := cmd.Commands()
	if len(subs) < 10 {
		t.Errorf("expected at least 10 subcommands, got %d", len(subs))
	}
	expected := []string{"version", "config-validate", "serve", "pg", "sync", "dbkey", "failover", "adopt-as-secondary", "runbook", "sla", "doctor", "init"}
	for _, name := range expected {
		found := false
		for _, sub := range subs {
			if sub.Name() == name {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("missing subcommand %q", name)
		}
	}
}

func TestLoadConfigMissingFile(t *testing.T) {
	g := &globalFlags{configPath: "/nonexistent.yaml"}
	_, err := loadConfig(g)
	if err == nil {
		t.Fatal("expected error for missing config")
	}
}

func TestFindSecondaryFound(t *testing.T) {
	cfg := &config.Config{
		Secondaries: []config.SiteConfig{
			{Name: "s1"},
			{Name: "s2"},
		},
	}
	got, err := findSecondary(cfg, "s2")
	if err != nil {
		t.Fatalf("findSecondary: %v", err)
	}
	if got.Name != "s2" {
		t.Errorf("Name = %q, want s2", got.Name)
	}
}

func TestFindSecondaryNotFound(t *testing.T) {
	cfg := &config.Config{
		Secondaries: []config.SiteConfig{{Name: "s1"}},
	}
	_, err := findSecondary(cfg, "nonexistent")
	if err == nil {
		t.Fatal("expected error for unknown secondary")
	}
}

// Defaulting to Secondaries[0] let config-file order decide which replica
// became the primary, which auto-failover already refuses to do.
func TestFailoverTarget(t *testing.T) {
	one := []config.SiteConfig{{Name: "dr1"}}
	two := []config.SiteConfig{{Name: "dr1"}, {Name: "dr2"}}
	tests := []struct {
		name        string
		secondaries []config.SiteConfig
		flag        string
		want        string
		wantErr     []string
	}{
		{name: "one secondary, no flag", secondaries: one, want: "dr1"},
		{name: "one secondary, matching flag", secondaries: one, flag: "dr1", want: "dr1"},
		{name: "one secondary, unknown flag", secondaries: one, flag: "nope", wantErr: []string{`"nope"`}},
		{name: "several secondaries, no flag", secondaries: two, wantErr: []string{"--secondary", "dr1", "dr2"}},
		{name: "several secondaries, explicit second", secondaries: two, flag: "dr2", want: "dr2"},
		{name: "several secondaries, unknown flag", secondaries: two, flag: "nope", wantErr: []string{`"nope"`}},
		{name: "no secondaries", wantErr: []string{"no secondaries"}},
		{name: "no secondaries, flag set", flag: "dr1", wantErr: []string{`"dr1"`}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := &config.Config{Secondaries: tt.secondaries}
			got, err := failoverTarget(cfg, tt.flag)
			if tt.wantErr != nil {
				if err == nil {
					t.Fatalf("failoverTarget(%q) = %q, want error", tt.flag, got)
				}
				for _, sub := range tt.wantErr {
					if !strings.Contains(err.Error(), sub) {
						t.Errorf("error %q does not mention %q", err, sub)
					}
				}
				return
			}
			if err != nil {
				t.Fatalf("failoverTarget(%q): %v", tt.flag, err)
			}
			if got != tt.want {
				t.Errorf("failoverTarget(%q) = %q, want %q", tt.flag, got, tt.want)
			}
		})
	}
}

// buildSiteReconcilers is the unit that must run once per secondary.
// Previously buildReconcilers used Secondaries[0] only, so every replica
// after the first received no git, object storage, registry, consistency
// or API reconciler at all — and nothing said so.
func TestBuildSiteReconcilersCoversEachSecondary(t *testing.T) {
	cfg := &config.Config{
		Primary: config.SiteConfig{
			Name:        "primary",
			ExternalURL: "https://p.example.com",
			SSHHost:     "p.example.com",
			Git:         config.GitStorage{Mode: "rsync", ReposPath: "/repos"},
			ObjectStore: config.ObjectStoreConfig{Backend: "fs", FSPaths: []string{"/uploads"}},
		},
		Secondaries: []config.SiteConfig{
			{Name: "secondary-us", ExternalURL: "https://us.example.com", Git: config.GitStorage{ReposPath: "/repos"}},
			{Name: "secondary-eu", ExternalURL: "https://eu.example.com", Git: config.GitStorage{ReposPath: "/repos"}},
		},
	}

	seen := map[string]bool{}
	for i := range cfg.Secondaries {
		recs, err := buildSiteReconcilers(t.Context(), cfg, &cfg.Secondaries[i], &pgreconciler.Reconciler{}, true, writeguard.NewGate())
		if err != nil {
			t.Fatalf("buildSiteReconcilers[%d]: %v", i, err)
		}
		if len(recs) == 0 {
			t.Fatalf("secondary %q got no reconcilers", cfg.Secondaries[i].Name)
		}
		for _, r := range recs {
			if seen[r.Name()] {
				t.Errorf("duplicate reconciler name %q — metrics from two "+
					"secondaries would collide on the component label", r.Name())
			}
			seen[r.Name()] = true
		}
	}

	for _, want := range []string{
		"git_rsync@secondary-us", "git_rsync@secondary-eu",
		"fs_storage@secondary-us", "fs_storage@secondary-eu",
		"consistency_sweep@secondary-us", "consistency_sweep@secondary-eu",
	} {
		if !seen[want] {
			t.Errorf("missing reconciler %q; got %v", want, keys(seen))
		}
	}
}

func keys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// A single-secondary deployment — the overwhelmingly common case, and
// the only one that worked before multi-secondary support — must keep
// its original metric component labels, so existing dashboards and
// alerts keep matching after an upgrade.
func TestSingleSecondaryKeepsUnqualifiedReconcilerNames(t *testing.T) {
	cfg := &config.Config{
		Primary: config.SiteConfig{
			Name: "primary", ExternalURL: "https://p.example.com", SSHHost: "p.example.com",
			Git:         config.GitStorage{Mode: "rsync", ReposPath: "/repos"},
			ObjectStore: config.ObjectStoreConfig{Backend: "fs", FSPaths: []string{"/uploads"}},
		},
		Secondaries: []config.SiteConfig{
			{Name: "secondary-us", ExternalURL: "https://us.example.com", Git: config.GitStorage{ReposPath: "/repos"}},
		},
	}
	recs, err := buildSiteReconcilers(t.Context(), cfg, &cfg.Secondaries[0], &pgreconciler.Reconciler{}, true, writeguard.NewGate())
	if err != nil {
		t.Fatalf("buildSiteReconcilers: %v", err)
	}
	for _, r := range recs {
		if strings.Contains(r.Name(), "@") {
			t.Errorf("reconciler name %q gained a site suffix with only one secondary", r.Name())
		}
	}

	// Add a second secondary and the names must disambiguate.
	cfg.Secondaries = append(cfg.Secondaries,
		config.SiteConfig{Name: "secondary-eu", Git: config.GitStorage{ReposPath: "/repos"}})
	recs, err = buildSiteReconcilers(t.Context(), cfg, &cfg.Secondaries[0], &pgreconciler.Reconciler{}, true, writeguard.NewGate())
	if err != nil {
		t.Fatalf("buildSiteReconcilers: %v", err)
	}
	for _, r := range recs {
		if !strings.Contains(r.Name(), "@secondary-us") {
			t.Errorf("reconciler name %q must name its site with several secondaries", r.Name())
		}
	}
}

// Accepting an already writable secondary is opt-in, never a default.
func TestFailoverResumeFlagDefaultsToOff(t *testing.T) {
	f := newFailoverCmd(&globalFlags{}).Flags().Lookup("resume")
	if f == nil || f.DefValue != "false" {
		t.Fatalf("resume flag = %+v", f)
	}
}
