// Package dbkey checks that the secondary's db_key_base matches the
// primary's. The db_key_base is the GitLab Rails secret used to encrypt
// webhook secrets, access tokens, 2FA seeds, etc. For a true 1:1 replica
// the secondary MUST share this key so the GitLab application itself
// (not our tool) can decrypt columns on the secondary.
//
// This package reads the key from each site's gitlab.rb config file via
// SSH. It never decrypts anything — it only compares the key bytes.
package dbkey

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"go.yaml.in/yaml/v3"

	"github.com/lknappich/syncctl/internal/sshexec"
)

var dbKeyRe = regexp.MustCompile(`^\s*gitlab_rails\['db_key_base'\]\s*=\s*['"]?([A-Za-z0-9_-]+)`)

// Check fetches the db_key_base from primary and secondary via SSH and
// compares them. Returns nil if they match, an error describing the
// mismatch otherwise. The key value itself is never logged.
func Check(ctx context.Context, primarySSH, secondarySSH string) error {
	return CheckWithRunner(ctx, primarySSH, secondarySSH, sshexec.Default)
}

// CheckWithConfig is like Check but uses the provided SSH config for
// host-key verification.
func CheckWithConfig(ctx context.Context, primarySSH, secondarySSH string, sshCfg sshexec.Config) error {
	return CheckWithRunner(ctx, primarySSH, secondarySSH, sshCfg)
}

// CheckWithRunner accepts any sshexec.Runner (e.g. a mock in tests).
func CheckWithRunner(ctx context.Context, primarySSH, secondarySSH string, runner sshexec.Runner) error {
	pKey, err := fetchKey(ctx, primarySSH, runner)
	if err != nil {
		return fmt.Errorf("primary db_key_base: %w", err)
	}
	sKey, err := fetchKey(ctx, secondarySSH, runner)
	if err != nil {
		return fmt.Errorf("secondary db_key_base: %w", err)
	}
	if !slices.Equal(pKey, sKey) {
		return fmt.Errorf("%w: update the secondary's /etc/gitlab/gitlab.rb and run `gitlab-ctl reconfigure`", ErrKeyMismatch)
	}
	return nil
}

// ErrKeyMismatch reports that both keys were read successfully and
// differ. Callers use it to tell a definite mismatch apart from a key
// that could not be read at all — during a failover the primary is
// usually unreachable, and that must not be mistaken for a mismatch.
var ErrKeyMismatch = errors.New("db_key_base mismatch: primary and secondary keys differ")

// keyContextLines is how many lines after `db_key_base:` are read. It bounds
// how many keys of a list can be compared.
const keyContextLines = 20

var yamlKeyRe = regexp.MustCompile(`^\s*db_key_base:`)

// parseSecretsYML returns the keys in a secrets.yml excerpt that starts at
// db_key_base. Up to GitLab 19.6 it is one value. 19.7 writes a list, in which
// the order matters: every key decrypts, the last one encrypts. Errors never
// quote the input, which is secret.
func parseSecretsYML(excerpt string) ([]string, error) {
	lines := strings.Split(excerpt, "\n")
	start := slices.IndexFunc(lines, yamlKeyRe.MatchString)
	if start < 0 {
		return nil, errKeyNotFound
	}
	end := start + 1
	for end < len(lines) && strings.HasPrefix(strings.TrimSpace(lines[end]), "- ") {
		end++
	}
	if end-start-1 >= keyContextLines {
		return nil, fmt.Errorf("db_key_base lists %d keys or more, too many to compare", keyContextLines)
	}
	var doc map[string]yaml.Node
	if yaml.Unmarshal([]byte(strings.Join(lines[start:end], "\n")), &doc) != nil {
		return nil, errKeyUnreadable
	}
	node := doc["db_key_base"]
	entries := []*yaml.Node{&node}
	if node.Kind == yaml.SequenceNode {
		entries = node.Content
	}
	var keys []string
	for _, e := range entries {
		if e.Kind != yaml.ScalarNode || e.Tag == "!!null" || e.Value == "" {
			return nil, errKeyUnreadable
		}
		keys = append(keys, e.Value)
	}
	if len(keys) == 0 {
		return nil, errKeyUnreadable
	}
	return keys, nil
}

var (
	errKeyNotFound   = errors.New("db_key_base not found in secrets.yml or gitlab.rb")
	errKeyUnreadable = errors.New("db_key_base in secrets.yml has an unknown format")
)

// fetchKey SSHes to host and extracts the db_key_base. It checks both
// /etc/gitlab/gitlab.rb (when explicitly set) and the generated
// /var/opt/gitlab/gitlab-rails/etc/secrets.yml (Omnibus default location).
// Returns the keys or an error. They are never printed by callers.
func fetchKey(ctx context.Context, sshHost string, runner sshexec.Runner) ([]string, error) {
	if err := sshexec.CheckHost(sshHost); err != nil {
		return nil, err
	}

	key, err := tryFetchKey(ctx, sshHost, runner, true)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		key, err = tryFetchKey(ctx, sshHost, runner, false)
		if err != nil {
			return nil, fmt.Errorf("ssh %s: %w", sshHost, err)
		}
	}
	if m := dbKeyRe.FindStringSubmatch(key); m != nil {
		return []string{m[1]}, nil
	}
	keys, err := parseSecretsYML(key)
	if err != nil {
		return nil, fmt.Errorf("%w on %s", err, sshHost)
	}
	return keys, nil
}

func tryFetchKey(ctx context.Context, sshHost string, runner sshexec.Runner, withSudo bool) (string, error) {
	secrets := fmt.Sprintf("grep -A %d 'db_key_base' /var/opt/gitlab/gitlab-rails/etc/secrets.yml 2>/dev/null || ", keyContextLines)
	cmd := secrets + "grep \"gitlab_rails\\['db_key_base'\\]\" /etc/gitlab/gitlab.rb 2>/dev/null || true"
	if withSudo {
		cmd = "sudo " + secrets + cmd
	}
	out, err := runner.CombinedOutput(ctx, sshHost, cmd)
	if err != nil {
		return "", err
	}
	return string(out), nil
}
