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
else
	printf 'skip full install (needs CI=true and passwordless sudo)\n'
fi

printf '\n%d passed, %d failed\n' "$pass" "$fail"
[[ $fail -eq 0 ]]
