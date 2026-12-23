// Package rsyncpull builds the command that mirrors a directory of the
// primary into a local, typically git-owned, directory with rsync.
package rsyncpull

import (
	"fmt"
	"os"
	"os/user"
	"path"
	"strings"
)

// The accounts Omnibus GitLab's data belongs to by default. They are fixed
// rather than looked up: the path to look at is under the control of the
// account that could abuse the answer.
const (
	GitUser      = "git"
	RegistryUser = "registry"
)

// Identity is the account syncctl runs as, and what its ssh needs to keep
// working when rsync is started as root.
type Identity struct {
	Name     string
	UID, GID int
	Home     string
	AuthSock string
}

// Self returns the Identity of the running process.
func Self() Identity {
	var name string
	if u, err := user.Current(); err == nil {
		name = u.Username
	}
	return Identity{
		Name:     name,
		UID:      os.Geteuid(),
		GID:      os.Getegid(),
		Home:     os.Getenv("HOME"),
		AuthSock: os.Getenv("SSH_AUTH_SOCK"),
	}
}

// Spec describes one mirror pull.
type Spec struct {
	SSHCommand  string // as built by sshexec.Config.SSHString
	Destination string // [user@]host
	Source      string // directory on the primary
	Target      string // local directory
	Owner       string // local account that does the copying, never root
	DryRun      bool
}

// Command returns the program and argv that make Target mirror Source.
//
// The local file access never happens as root. GitLab's data lies below
// directories that the account owning it can write, so that account could
// swap in a symlink and have a root receiver delete and write through it.
// --copy-as (rsync 3.2.0, older versions reject it) makes rsync switch to
// Owner before it resolves Target, and after it has started the transport.
//
// The switch needs root, so unless syncctl is root or Owner itself, rsync
// runs under "sudo -n", which fails instead of prompting when the rule is
// missing.
//
// The ssh that rsync spawns must not stay root, or it would use root's keys
// and known_hosts, so setpriv returns it to the invoking account first. sudo
// has scrubbed the environment by then, hence the explicit variables.
func (id Identity) Command(s Spec) (string, []string, error) {
	user, group, _ := strings.Cut(s.Owner, ":")
	if user == "" || isRoot(user) || isRoot(group) {
		return "", nil, fmt.Errorf("refusing to copy into %q as %q: the local copy must not run as root", s.Target, s.Owner)
	}
	// The receiver deletes whatever the source lacks, so an unset path,
	// which would become "/", must not get that far.
	for _, p := range []string{s.Source, s.Target} {
		if !path.IsAbs(p) || path.Clean(p) == "/" {
			return "", nil, fmt.Errorf("refusing to rsync path %q: want an absolute directory other than /", p)
		}
	}

	// Writing its own files takes no other account and so no sudo rule.
	asSelf := id.UID != 0 && id.Name == s.Owner
	transport := s.SSHCommand
	if id.UID != 0 && !asSelf {
		transport = id.dropPrivileges() + " " + transport
	}
	args := []string{
		"-az", "--delete", "--checksum",
		// Nothing in GitLab's data needs these, so do not create them on the
		// primary's say-so.
		"--no-devices", "--no-specials", "--chmod=Fu-s,Fg-s",
	}
	if !asSelf {
		args = append(args, "--copy-as="+s.Owner)
	}
	args = append(args,
		// -s stops the remote shell from expanding the path, so one
		// containing spaces or glob characters is taken literally.
		"-s",
		"-e", transport,
		"--rsync-path", "sudo rsync",
	)
	if s.DryRun {
		args = append(args, "--dry-run")
	}
	args = append(args, s.Destination+":"+s.Source+"/", s.Target+"/")

	if id.UID == 0 || asSelf {
		return "rsync", args, nil
	}
	return "sudo", append([]string{"-n", "rsync"}, args...), nil
}

func isRoot(account string) bool { return account == "root" || account == "0" }

func (id Identity) dropPrivileges() string {
	words := []string{
		"setpriv",
		fmt.Sprintf("--reuid=%d", id.UID),
		fmt.Sprintf("--regid=%d", id.GID),
		"--init-groups", "--",
	}
	var env []string
	if id.Home != "" {
		env = append(env, rsyncQuote("HOME="+id.Home))
	}
	if id.AuthSock != "" {
		env = append(env, rsyncQuote("SSH_AUTH_SOCK="+id.AuthSock))
	}
	if len(env) > 0 {
		words = append(append(words, "env"), env...)
	}
	return strings.Join(words, " ")
}

// rsyncQuote quotes one word of rsync's -e value. rsync splits it on spaces
// itself: there is no backslash escaping, and a doubled quote inside a quoted
// word stands for the quote.
func rsyncQuote(s string) string {
	if !strings.ContainsAny(s, ` '"`) {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", "''") + "'"
}
