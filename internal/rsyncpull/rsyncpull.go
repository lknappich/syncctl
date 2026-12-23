// Package rsyncpull builds the command that mirrors a directory of the
// primary into a local, typically git-owned, directory with rsync.
package rsyncpull

import (
	"fmt"
	"os"
	"path"
	"strings"
)

// Identity is the account syncctl runs as, and what its ssh needs to keep
// working when rsync is started as root.
type Identity struct {
	UID, GID int
	Home     string
	AuthSock string
}

// Self returns the Identity of the running process.
func Self() Identity {
	return Identity{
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
	DryRun      bool
}

// Command returns the program and argv that make Target mirror Source.
//
// Unless syncctl is root, the local rsync runs under "sudo -n": only root
// can write below git-owned directories and give the files their source's
// owner, which rsync maps by name, so differing uids between hosts do not
// matter. -n makes a missing sudoers rule fail instead of prompting.
//
// The ssh that rsync spawns must not stay root, or it would use root's keys
// and known_hosts, so setpriv returns it to the invoking account first. sudo
// has scrubbed the environment by then, hence the explicit variables.
func (id Identity) Command(s Spec) (string, []string, error) {
	// The receiver deletes whatever the source lacks, so an unset path,
	// which would become "/", must not get that far.
	for _, p := range []string{s.Source, s.Target} {
		if !path.IsAbs(p) || path.Clean(p) == "/" {
			return "", nil, fmt.Errorf("refusing to rsync path %q: want an absolute directory other than /", p)
		}
	}

	transport := s.SSHCommand
	if id.UID != 0 {
		transport = id.dropPrivileges() + " " + transport
	}
	args := []string{
		"-az", "--delete", "--checksum",
		// Nothing in GitLab's data needs these, and a root receiver must not
		// create them on the primary's say-so.
		"--no-devices", "--no-specials", "--chmod=Fu-s,Fg-s",
		// -s stops the remote shell from expanding the path, so one
		// containing spaces or glob characters is taken literally.
		"-s",
		"-e", transport,
		"--rsync-path", "sudo rsync",
	}
	if s.DryRun {
		args = append(args, "--dry-run")
	}
	args = append(args, s.Destination+":"+s.Source+"/", s.Target+"/")

	if id.UID == 0 {
		return "rsync", args, nil
	}
	return "sudo", append([]string{"-n", "rsync"}, args...), nil
}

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
