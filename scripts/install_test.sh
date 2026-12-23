#!/usr/bin/env bash
# Tests for install.sh. Function tests run anywhere. The full install
# runs only on a disposable CI runner, because it creates a system user
# and writes to /usr/local/bin and /etc.
set -euo pipefail

here=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
repo=$(cd "$here/.." && pwd)
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT

pass=0
fail=0
ok() { pass=$((pass + 1)); printf 'ok   %s\n' "$1"; }
nok() { fail=$((fail + 1)); printf 'FAIL %s\n' "$1"; }
expect_success() { local name=$1; shift; if ("$@") >"$work/out" 2>&1; then ok "$name"; else nok "$name"; sed 's/^/     /' "$work/out"; fi; }
expect_failure() { local name=$1; shift; if ("$@") >"$work/out" 2>&1; then nok "$name (unexpectedly succeeded)"; else ok "$name"; fi; }

# shellcheck source=scripts/install.sh
source "$repo/scripts/install.sh"

make_archive() {
	local out=$1 with_unit=$2 src="$work/src-$RANDOM"
	mkdir -p "$src/deploy"
	go build -o "$src/syncctl" "$repo/cmd/syncctl"
	if [[ $with_unit == yes ]]; then
		cp "$repo/deploy/syncctl.service" "$src/deploy/"
		tar -czf "$out" -C "$src" syncctl deploy/syncctl.service
	else
		tar -czf "$out" -C "$src" syncctl
	fi
}

mkdir -p "$work/dl"
printf 'archive bytes' >"$work/dl/syncctl_9.9.9_linux_amd64.tar.gz"
(cd "$work/dl" && sha256sum syncctl_9.9.9_linux_amd64.tar.gz >good.txt)
printf '%064d  syncctl_9.9.9_linux_amd64.tar.gz\n' 0 >"$work/dl/bad.txt"
printf '%064d  syncctl_9.9.9_linux_arm64.tar.gz\n' 0 >"$work/dl/other.txt"

expect_success "checksum matches" verify_checksum "$work/dl" syncctl_9.9.9_linux_amd64.tar.gz good.txt
expect_failure "checksum mismatch is rejected" verify_checksum "$work/dl" syncctl_9.9.9_linux_amd64.tar.gz bad.txt
expect_failure "archive missing from checksums is rejected" verify_checksum "$work/dl" syncctl_9.9.9_linux_amd64.tar.gz other.txt

make_archive "$work/with-unit.tar.gz" yes
make_archive "$work/without-unit.tar.gz" no

mkdir -p "$work/release/v9.9.9"
cp "$work/with-unit.tar.gz" "$work/release/v9.9.9/syncctl_9.9.9_linux_$(goarch).tar.gz"
(cd "$work/release/v9.9.9" && sha256sum ./*.tar.gz | sed 's#  \./#  #' >syncctl_9.9.9_checksums.txt)
# fetch_release calls these stubs instead of the real commands.
# shellcheck disable=SC2329
curl() {
	local out="" url=""
	while (($#)); do
		case $1 in
		-o) out=$2; shift 2 ;;
		-*) shift ;;
		*) url=$1; shift ;;
		esac
	done
	cp "$work/release/${url#https://github.com/"$REPO"/releases/download/}" "$out"
}
# shellcheck disable=SC2329
gh() { return 1; }
expect_success "fetch_release downloads and verifies" fetch_release v9.9.9 "$work/fetched"
expect_success "fetched archive is where the caller looks" test -f "$work/fetched/$(archive_name v9.9.9)"
printf 'tampered' >>"$work/release/v9.9.9/syncctl_9.9.9_linux_$(goarch).tar.gz"
expect_failure "fetch_release rejects a tampered archive" fetch_release v9.9.9 "$work/fetched2"
unset -f curl gh
expect_success "archive with unit extracts" extract_archive "$work/with-unit.tar.gz" "$work/x1"
expect_failure "archive without unit is rejected" extract_archive "$work/without-unit.tar.gz" "$work/x2"

expect_success "unit runs the binary the script installs" grep -qx "ExecStart=$BIN serve -c $CONFIG" "$repo/deploy/syncctl.service"
expect_success "unit reads the env file the script writes" grep -qx "EnvironmentFile=$ENV_FILE" "$repo/deploy/syncctl.service"
expect_success "unit runs as the user the script creates" grep -qx "User=$SVC_USER" "$repo/deploy/syncctl.service"

# shellcheck disable=SC2016 # the characters must stay literal
weird='p@ss w$rd"#'"'"'\`x`'
cat >"$work/cfg.yaml" <<'YAML'
primary:
  ssh_host: admin@primary.example.com:2222
  postgres:
    password: ${PG_CTRL_PASSWORD}
    replication_password: ${PG_REPL_PASSWORD}
# secret_token: ${WEBHOOK_SECRET_TOKEN}
secondaries:
  - ssh_host: "secondary.example.com"
    postgres:
      password: ${PG_CTRL_PASSWORD}
  - ssh_host: '[2001:db8::1]:22'
YAML
expect_success "env vars come from the config, once each, skipping comments" \
	test "$(config_env_vars "$work/cfg.yaml" | tr '\n' ' ')" = "PG_CTRL_PASSWORD PG_REPL_PASSWORD "
expect_success "ssh endpoints are host and port, user dropped" \
	test "$(ssh_endpoints "$work/cfg.yaml" | tr '\n' ';')" = "primary.example.com 2222;secondary.example.com 22;2001:db8::1 22;"
write_env_file "$work/env" WEIRD "$weird" PLAIN plain
expect_success "env file is private" test "$(stat -c %a "$work/env")" = 600
expect_success "a secret with quotes, dollar, backslash and backtick survives bash" \
	test "$(bash -c 'set -a; . "$1"; printf %s "$WEIRD"' _ "$work/env")" = "$weird"
(umask 022 && printf 'stale' >"$work/env3.new")
write_env_file "$work/env3" A b
expect_success "a stale temp file does not widen the env file's mode" test "$(stat -c %a "$work/env3")" = 600
expect_failure "a secret with a newline is refused" write_env_file "$work/env2" BAD $'a\nb'
cp "$work/cfg.yaml" "$work/cfg-ssh.yaml"
expect_success "known_hosts setting is added when there is no ssh section" add_known_hosts_setting "$work/cfg-ssh.yaml"
expect_success "added setting is a top-level ssh block" grep -qx "  known_hosts_file: $KNOWN_HOSTS" "$work/cfg-ssh.yaml"
expect_success "adding the setting twice is a no-op" add_known_hosts_setting "$work/cfg-ssh.yaml"
expect_success "the setting appears once" test "$(grep -c known_hosts_file "$work/cfg-ssh.yaml")" = 1
printf 'ssh:\n  strict_host_key_checking: "yes"\n' >"$work/cfg-own-ssh.yaml"
expect_failure "an existing ssh section without the setting is left for the admin" add_known_hosts_setting "$work/cfg-own-ssh.yaml"

# Update tests run install.sh's real main() in its own bash process, so
# set -e and traps behave as installed, against an install below $work/host
# with systemd and root-only steps stubbed out.
cat >"$work/harness.sh" <<'SH'
source "$INSTALL_SH"
host=$HOST
BIN=$host/bin/syncctl
UNIT=$host/systemd/syncctl.service
ETC_DIR=$host/etc
CONFIG=$ETC_DIR/config.yaml
ENV_FILE=$ETC_DIR/syncctl.env
SVC_HOME=$host/home
preflight() { :; }
ensure_user() { :; }
configure() { echo configure >>"$host/calls"; return 1; }
runuser() {
	shift 3
	"$@"
}
systemd-run() {
	while [[ $1 == -* ]]; do
		if [[ $1 == -p ]]; then
			echo "run $2" >>"$host/calls"
			shift
		fi
		shift
	done
	"$@"
}
start_service() {
	echo 0 >"$host/ticks"
	echo 0 >"$host/restarts"
	if grep -q CRASH_AT_ONCE "$BIN"; then
		echo activating >"$host/state"
	else
		echo active >"$host/state"
	fi
}
systemctl() {
	case $1 in
	is-enabled) [[ -f $host/enabled ]] ;;
	is-active)
		cat "$host/state"
		[[ $(cat "$host/state") == active ]]
		;;
	show)
		case $3 in
		ActiveState) cat "$host/state" ;;
		NRestarts) cat "$host/restarts" ;;
		esac
		;;
	restart)
		echo restart >>"$host/calls"
		start_service
		;;
	*) echo "$1" >>"$host/calls" ;;
	esac
}
sleep() {
	local ticks
	ticks=$(($(cat "$host/ticks") + 1))
	echo "$ticks" >"$host/ticks"
	((ticks == 3)) || return 0
	if grep -q CRASH_LATER "$BIN"; then echo activating >"$host/state"; fi
	if grep -q CRASH_AND_RETURN "$BIN"; then echo 1 >"$host/restarts"; fi
	if grep -q INTERRUPT "$BIN"; then kill -TERM $$; fi
}
journalctl() { echo "fake journal: the new binary crashed"; }
main "$@"
SH

# fake_release NAME [MARKER] builds $work/NAME.tar.gz around a shell
# script that stands in for the binary. MARKER tells the stubs how it
# misbehaves.
fake_release() {
	local name=$1 marker=${2:-} src="$work/rel-$1"
	mkdir -p "$src/deploy"
	cat >"$src/syncctl" <<SH
#!/usr/bin/env bash
# $marker
case \$1 in
version) echo "syncctl $name" ;;
config-validate)
	if [[ \$(sed -n 2p "\$0") == *REJECT_CONFIG ]]; then
		echo "error: parse config: field bogus not found" >&2
		exit 1
	fi
	;;
esac
SH
	chmod 0755 "$src/syncctl"
	printf '# unit of %s\n' "$name" >"$src/deploy/syncctl.service"
	tar -czf "$work/$name.tar.gz" -C "$src" syncctl deploy/syncctl.service
}

# new_host STATE sets up an enabled, configured install of release v1.
new_host() {
	host=$work/host
	rm -rf "$host"
	mkdir -p "$host/bin" "$host/systemd" "$host/etc" "$host/home/.ssh"
	cp "$work/rel-v1/syncctl" "$host/bin/syncctl"
	cp "$work/rel-v1/deploy/syncctl.service" "$host/systemd/syncctl.service"
	echo 'primary: {}' >"$host/etc/config.yaml"
	echo 'A="b"' >"$host/etc/syncctl.env"
	echo 'ssh-ed25519 AAAA test' >"$host/home/.ssh/id_ed25519.pub"
	touch "$host/enabled" "$host/calls"
	echo "$1" >"$host/state"
	echo 0 >"$host/restarts"
	echo 0 >"$host/ticks"
}

# update RELEASE runs install.sh on the fake host; sets $status and $work/update.out.
update() {
	status=0
	HOST=$work/host INSTALL_SH=$repo/scripts/install.sh \
		bash "$work/harness.sh" --archive "$work/$1.tar.gz" >"$work/update.out" 2>&1 </dev/null || status=$?
}

installed_is() {
	cmp "$work/rel-$1/syncctl" "$work/host/bin/syncctl" &&
		cmp "$work/rel-$1/deploy/syncctl.service" "$work/host/systemd/syncctl.service"
}
said() { grep -q -- "$1" "$work/update.out" || { cat "$work/update.out"; return 1; }; }
restarts_called() { grep -cx restart "$work/host/calls" || true; }
no_leftovers() { test -z "$(find "$work/host" -name '*.new')"; }

fake_release v1
fake_release v2
fake_release v2-invalid REJECT_CONFIG
fake_release v2-crash CRASH_AT_ONCE
fake_release v2-late CRASH_LATER
fake_release v2-flap CRASH_AND_RETURN
fake_release v2-interrupt INTERRUPT

new_host active
update v2
expect_success "healthy update succeeds" test "$status" = 0
expect_success "healthy update installs the new binary and unit" installed_is v2
expect_success "healthy update restarts once" test "$(restarts_called)" = 1
expect_success "healthy update says so" said 'restarted the syncctl service'
expect_success "healthy update keeps the previous binary" cmp "$work/rel-v1/syncctl" "$work/host/bin/syncctl.prev"
expect_success "healthy update keeps the previous unit" cmp "$work/rel-v1/deploy/syncctl.service" "$work/host/systemd/syncctl.service.prev"
expect_success "new binary is checked as the service user" grep -qx "run User=$SVC_USER" "$work/host/calls"
expect_success "new binary is checked with the service's environment" grep -qx "run EnvironmentFile=$work/host/etc/syncctl.env" "$work/host/calls"
expect_success "healthy update leaves no temp files" no_leftovers

: >"$work/host/calls"
update v2
expect_success "unchanged re-run succeeds" test "$status" = 0
expect_success "unchanged re-run does not restart" test "$(restarts_called)" = 0
expect_success "unchanged re-run keeps the previous binary" cmp "$work/rel-v1/syncctl" "$work/host/bin/syncctl.prev"

new_host active
update v2-invalid
expect_success "rejected config fails the update" test "$status" != 0
expect_success "rejected config leaves the old install" installed_is v1
expect_success "rejected config does not restart" test "$(restarts_called)" = 0
expect_success "rejected config shows the validator output" said 'field bogus not found'
expect_success "rejected config says nothing changed" said 'nothing was changed'
expect_success "rejected config leaves no temp files" no_leftovers

for release in v2-crash v2-late v2-flap; do
	new_host active
	update "$release"
	expect_success "$release: update fails" test "$status" != 0
	expect_success "$release: old install is restored" installed_is v1
	expect_success "$release: old version is restarted" test "$(restarts_called)" = 2
	expect_success "$release: journal of the failed start is shown" said 'fake journal'
	expect_success "$release: message names the running version" said 'syncctl v1 is running again'
done

new_host inactive
update v2
expect_success "stopped service: update succeeds" test "$status" = 0
expect_success "stopped service: new binary is installed" installed_is v2
expect_success "stopped service: it is not started" test "$(restarts_called)" = 0
expect_success "stopped service: the script says so" said 'left stopped'

new_host failed
update v2
expect_success "failed service is restarted by an update" test "$(restarts_called)" = 1

new_host active
cp "$work/rel-v2-crash/syncctl" "$work/host/bin/syncctl"
cp "$work/rel-v2-crash/deploy/syncctl.service" "$work/host/systemd/syncctl.service"
update v2-late
expect_success "broken previous version: update fails" test "$status" != 0
expect_success "broken previous version: not reported as running" said 'does not stay up either'

new_host active
update v2-interrupt
expect_success "interrupted update fails" test "$status" != 0
expect_success "interrupted update restores the old install" installed_is v1
expect_success "interrupted update restarts the old version" test "$(restarts_called)" = 2
expect_success "interrupted update leaves no temp files" no_leftovers

new_host inactive
rm "$work/host/enabled"
update v2-invalid
expect_success "configured but disabled: rejected config leaves the old install" installed_is v1

new_host inactive
rm "$work/host/enabled" "$work/host/bin/syncctl" "$work/host/etc/config.yaml" "$work/host/etc/syncctl.env"
update v2
expect_success "fresh install succeeds" test "$status" = 0
expect_success "fresh install installs and configures" installed_is v2
expect_success "fresh install runs configure" grep -qx configure "$work/host/calls"

new_host active
rm "$work/host/bin/syncctl"
update v2
expect_success "enabled install with a missing binary is repaired" installed_is v2

if [[ ${CI:-} == true ]] && sudo -n true 2>/dev/null; then
	pubkey="$SVC_HOME/.ssh/id_ed25519.pub"
	expect_success "install from archive" sudo bash "$repo/scripts/install.sh" --archive "$work/with-unit.tar.gz"
	expect_success "installed binary runs" "$BIN" version
	expect_success "unit installed" test -f "$UNIT"
	expect_success "service user exists" id -u "$SVC_USER"
	expect_success "ssh key created" sudo test -f "$pubkey"
	expect_success "config dir is root:$SVC_USER 0750" test "$(stat -c '%U:%G %a' "$ETC_DIR")" = "root:$SVC_USER 750"
	key_before=$(sudo sha256sum "$pubkey")
	bin_before=$(stat -c %Y "$BIN")
	expect_success "second install succeeds" sudo bash "$repo/scripts/install.sh" --archive "$work/with-unit.tar.gz"
	expect_success "second install keeps the ssh key" test "$(sudo sha256sum "$pubkey")" = "$key_before"
	expect_success "second install leaves an identical binary alone" test "$(stat -c %Y "$BIN")" = "$bin_before"
	victim=$(sudo mktemp -d)
	sudo runuser -u "$SVC_USER" -- mv "$SVC_HOME/.ssh" "$SVC_HOME/.ssh.real"
	sudo runuser -u "$SVC_USER" -- ln -s "$victim" "$SVC_HOME/.ssh"
	sudo bash "$repo/scripts/install.sh" --archive "$work/with-unit.tar.gz" >/dev/null 2>&1 || true
	expect_success "re-run does not chown a path the service user planted" test "$(sudo stat -c '%U %a' "$victim")" = "root 700"
	sudo runuser -u "$SVC_USER" -- rm "$SVC_HOME/.ssh"
	sudo runuser -u "$SVC_USER" -- mv "$SVC_HOME/.ssh.real" "$SVC_HOME/.ssh"
	sudo rmdir "$victim"
	expect_failure "install from archive without unit fails" sudo bash "$repo/scripts/install.sh" --archive "$work/without-unit.tar.gz"
	expect_success "failed install leaves the binary alone" test "$(stat -c %Y "$BIN")" = "$bin_before"
	expect_success "unconfigured non-interactive run asks for an interactive one" \
		grep -q 'run it interactively' <(sudo bash "$repo/scripts/install.sh" --archive "$work/with-unit.tar.gz" </dev/null 2>&1)
	expect_failure "unconfigured install leaves the service disabled" systemctl is-enabled --quiet syncctl
	sed -e 's/^\(\s*host:\).*/\1 127.0.0.1/' -e 's/^\(\s*ssh_host:\).*/\1 127.0.0.1:1/' "$repo/deploy/config.example.yaml" >"$work/config.yaml"
	sudo install -m 0600 -o root -g root "$work/config.yaml" "$CONFIG"
	write_env_file "$work/env-root" PG_CTRL_PASSWORD a PG_REPL_PASSWORD b SEC_REPL_PASSWORD c S3_AK d S3_SK e WEIRD "$weird"
	sudo install -m 0600 -o root -g root "$work/env-root" "$ENV_FILE"
	expect_success "systemd reads a tricky secret unchanged" \
		test "$(sudo systemd-run --quiet --pipe --wait -p EnvironmentFile="$ENV_FILE" printenv WEIRD)" = "$weird"
	# shellcheck disable=SC2024 # the output file belongs to the calling user
	sudo bash "$repo/scripts/install.sh" --archive "$work/with-unit.tar.gz" </dev/null >"$work/configured.out" 2>&1 || true
	expect_success "configured run validates the config" grep -q 'configuration is valid' "$work/configured.out"
	expect_failure "failing doctor without a terminal does not start the service" systemctl is-active --quiet syncctl
	expect_success "an admin-written config becomes readable by the service" test "$(sudo stat -c '%U:%G %a' "$CONFIG")" = "root:$SVC_USER 640"
	expect_success "the service user sees the secrets" \
		test "$(sudo bash -c "source '$repo/scripts/install.sh'; with_env runuser -u $SVC_USER -- printenv S3_SK")" = e
	expect_success "env file stays root-only" test "$(sudo stat -c '%U:%G %a' "$ENV_FILE")" = "root:root 600"
	expect_failure "host keys are not pinned without confirmation" sudo test -e "$KNOWN_HOSTS"

	# An enabled but stopped service exercises the real systemd-run
	# config check without needing a database.
	sudo systemctl enable --quiet syncctl
	cp "$BIN" "$work/installed-before"
	mkdir -p "$work/next"
	tar -xzf "$work/with-unit.tar.gz" -C "$work/next"
	printf 'next' >>"$work/next/syncctl"
	tar -czf "$work/next.tar.gz" -C "$work/next" syncctl deploy/syncctl.service
	sudo cp "$CONFIG" "$work/config.good"
	printf '\nbogus_key: 1\n' | sudo tee -a "$CONFIG" >/dev/null
	expect_failure "update with a rejected config fails" sudo bash "$repo/scripts/install.sh" --archive "$work/next.tar.gz"
	expect_success "rejected update keeps the installed binary" cmp "$work/installed-before" "$BIN"
	sudo cp "$work/config.good" "$CONFIG"
	expect_success "update of a stopped service succeeds" sudo bash "$repo/scripts/install.sh" --archive "$work/next.tar.gz"
	expect_success "update installs the new binary" cmp "$work/next/syncctl" "$BIN"
	expect_success "update keeps the previous binary" cmp "$work/installed-before" "$BIN.prev"
	expect_failure "update does not start a stopped service" systemctl is-active --quiet syncctl
	sudo systemctl disable --quiet syncctl
else
	printf 'skip full install (needs CI=true and passwordless sudo)\n'
fi

printf '\n%d passed, %d failed\n' "$pass" "$fail"
[[ $fail -eq 0 ]]
