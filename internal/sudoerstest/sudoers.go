// Package sudoerstest checks in tests that SECURITY.md allows exactly the
// sudo commands syncctl sends: a missing rule fails only on a live system,
// and for the db_key_base check it does not even fail there.
package sudoerstest

import (
	"fmt"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"testing"
)

type rule struct {
	runAs, command string
	args           string
	wildcard       bool
}

var ruleLine = regexp.MustCompile(`^syncctl ALL=\(([a-z-]+)\) NOPASSWD: (\S+)(?: (.*))?$`)
var envLine = regexp.MustCompile(`^Defaults!(\S+) env_keep \+= "([A-Z_]+)"$`)

// Rules returns the lines of the sudoers examples in SECURITY.md.
func Rules(t testing.TB) []string {
	t.Helper()
	_, file, _, _ := runtime.Caller(0)
	raw, err := os.ReadFile(filepath.Join(filepath.Dir(file), "..", "..", "SECURITY.md"))
	if err != nil {
		t.Fatal(err)
	}
	_, section, ok := strings.Cut(string(raw), "### Recommended sudoers configuration")
	section, _, _ = strings.Cut(section, "\n### Host key verification")
	if !ok {
		t.Fatal("SECURITY.md has no sudoers section")
	}
	var lines []string
	fenced := false
	for _, line := range strings.Split(section, "\n") {
		if strings.HasPrefix(line, "```") {
			fenced = !fenced
		} else if fenced && line != "" && !strings.HasPrefix(line, "#") {
			lines = append(lines, line)
		}
	}
	return lines
}

// unescape undoes the two levels sudoers applies to command arguments, its
// own parser and fnmatch, and reports an unescaped wildcard.
func unescape(s string) (string, bool) {
	var parsed strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+1 < len(s) {
			i++
			if !strings.ContainsRune(`\,:=`, rune(s[i])) {
				parsed.WriteByte('\\')
			}
		}
		parsed.WriteByte(s[i])
	}
	p := parsed.String()
	var literal strings.Builder
	wildcard := false
	for i := 0; i < len(p); i++ {
		switch {
		case p[i] == '\\' && i+1 < len(p):
			i++
		case strings.ContainsRune("*?[", rune(p[i])):
			wildcard = true
		}
		literal.WriteByte(p[i])
	}
	return literal.String(), wildcard
}

// placeholders are the site's own values in the documented rules.
var placeholders = regexp.MustCompile(`<[a-z-]+>`)

// Check fails t for every sudo invocation in commands that no rule allows.
// values replaces the <placeholders> of the rules.
func Check(t testing.TB, values map[string]string, commands ...string) {
	t.Helper()
	var rules []rule
	keep := map[string][]string{}
	for _, line := range Rules(t) {
		line = placeholders.ReplaceAllStringFunc(line, func(p string) string {
			if v, ok := values[p]; ok {
				return v
			}
			return p
		})
		if m := envLine.FindStringSubmatch(line); m != nil {
			keep[m[1]] = append(keep[m[1]], m[2])
			continue
		}
		m := ruleLine.FindStringSubmatch(line)
		if m == nil {
			t.Fatalf("unreadable sudoers line: %s", line)
		}
		args, wildcard := unescape(m[3])
		rules = append(rules, rule{runAs: m[1], command: m[2], args: args, wildcard: wildcard})
	}
	for _, r := range rules {
		// rsync's command line varies, so its rule cannot be exact;
		// SECURITY.md has to say that such a rule amounts to root.
		if r.wildcard && path.Base(r.command) != "rsync" {
			t.Errorf("rule with a wildcard: %s %s", r.command, r.args)
		}
	}
	for _, command := range commands {
		for _, words := range segments(command) {
			if words[0] != "sudo" {
				continue
			}
			inv, err := parseSudo(words[1:])
			if err != nil {
				t.Errorf("%v: %s", err, command)
				continue
			}
			i := slices.IndexFunc(rules, func(r rule) bool {
				return r.runAs == inv.runAs && (r.command == inv.command || path.Base(r.command) == inv.command) &&
					r.args == strings.Join(inv.args, " ")
			})
			if i < 0 {
				t.Errorf("no sudoers rule for (%s) %s %s", inv.runAs, inv.command, strings.Join(inv.args, " "))
				continue
			}
			for _, name := range inv.env {
				if !slices.Contains(keep[rules[i].command], name) {
					t.Errorf("sudo refuses %s= for %s: no env_keep line", name, rules[i].command)
				}
			}
		}
	}
}

type invocation struct {
	runAs, command string
	args, env      []string
}

func parseSudo(words []string) (invocation, error) {
	inv := invocation{runAs: "root"}
	for len(words) > 0 {
		switch {
		case words[0] == "-n":
			words = words[1:]
		case words[0] == "-u" && len(words) > 1:
			inv.runAs, words = words[1], words[2:]
		case strings.Contains(words[0], "=") && !strings.HasPrefix(words[0], "-"):
			name, _, _ := strings.Cut(words[0], "=")
			inv.env, words = append(inv.env, name), words[1:]
		default:
			inv.command, inv.args = words[0], words[1:]
			return inv, nil
		}
	}
	return inv, fmt.Errorf("sudo without a command")
}

// segments splits a remote shell command into the words of each simple
// command, without redirections.
func segments(command string) [][]string {
	var all [][]string
	var words []string
	var word strings.Builder
	var quote byte
	started := false
	endWord := func() {
		if started && !strings.Contains(word.String(), ">/dev/null") {
			words = append(words, word.String())
		}
		word.Reset()
		started = false
	}
	endSegment := func() {
		endWord()
		if len(words) > 0 {
			all = append(all, words)
		}
		words = nil
	}
	for i := 0; i < len(command); i++ {
		c := command[i]
		switch {
		case quote == '\'' && c != '\'':
			word.WriteByte(c)
		case quote == '"' && c == '\\' && i+1 < len(command) && strings.IndexByte(`"\$`, command[i+1]) >= 0:
			i++
			word.WriteByte(command[i])
		case quote == '"' && c != '"':
			word.WriteByte(c)
		case quote != 0:
			quote = 0
		case c == '\'' || c == '"':
			quote, started = c, true
		case c == '\\' && i+1 < len(command):
			i++
			word.WriteByte(command[i])
			started = true
		case c == ' ':
			endWord()
		case c == '&' || c == '|' || c == ';':
			endSegment()
		default:
			word.WriteByte(c)
			started = true
		}
	}
	endSegment()
	return all
}
