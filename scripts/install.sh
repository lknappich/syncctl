#!/usr/bin/env bash
# Install or update syncctl on a GitLab secondary as a systemd service.
#
#   sudo bash install.sh                  newest release
#   sudo bash install.sh --version v1.3.0 a specific release
#   sudo bash install.sh --archive FILE   a local release archive (offline)
#
# Re-running it updates the binary and the unit and restarts the service
# if anything changed. It never runs `syncctl pg setup` and never touches
# another host.
set -euo pipefail

REPO=lknappich/syncctl
BIN=/usr/local/bin/syncctl
UNIT=/etc/systemd/system/syncctl.service
ETC_DIR=/etc/syncctl
CONFIG=$ETC_DIR/config.yaml
ENV_FILE=$ETC_DIR/syncctl.env
KNOWN_HOSTS=$ETC_DIR/known_hosts
SVC_USER=syncctl
SVC_HOME=/var/lib/syncctl
TMP=""

say() { printf '==> %s\n' "$*"; }
warn() { printf 'warning: %s\n' "$*" >&2; }
die() {
	printf 'install.sh: %s\n' "$*" >&2
	exit 1
}

usage() {
	sed -n '2,10s/^# \{0,1\}//p' "${BASH_SOURCE[0]:-$0}"
}

goarch() {
	case $(uname -m) in
	x86_64 | amd64) echo amd64 ;;
	aarch64 | arm64) echo arm64 ;;
	*) die "unsupported architecture $(uname -m); release builds exist for amd64 and arm64" ;;
	esac
}

preflight() {
	local need_download=$1 missing=() c
	[[ $(id -u) -eq 0 ]] || die "run as root: sudo bash install.sh"
	[[ $(uname -s) == Linux ]] || die "only Linux is supported"
	[[ -d /run/systemd/system ]] || die "systemd is not running on this host"
	for c in ssh ssh-keygen rsync git tar sha256sum install runuser; do
		command -v "$c" >/dev/null || missing+=("$c")
	done
	if [[ $need_download == yes ]]; then
		command -v curl >/dev/null || missing+=(curl)
	fi
	((${#missing[@]} == 0)) || die "missing required commands: ${missing[*]} (install them with your package manager)"
	command -v pg_basebackup >/dev/null ||
		warn "pg_basebackup is not on PATH; 'syncctl pg setup' needs it (on Omnibus: /opt/gitlab/embedded/bin)"
}

latest_version() {
	local url
	url=$(curl -fsSLI -o /dev/null -w '%{url_effective}' "https://github.com/$REPO/releases/latest") ||
		die "could not reach github.com to find the newest release"
	[[ $url == */tag/v* ]] || die "no published release found at github.com/$REPO"
	printf '%s\n' "${url##*/tag/}"
}

# verify_checksum DIR ARCHIVE SUMS checks ARCHIVE against its line in SUMS.
verify_checksum() {
	local dir=$1 archive=$2 sums=$3 line
	line=$(awk -v f="$archive" '$2 == f' "$dir/$sums")
	[[ -n $line ]] || die "$archive is not listed in $sums"
	(cd "$dir" && printf '%s\n' "$line" | sha256sum --check --strict --status) ||
		die "checksum mismatch for $archive; refusing to install it"
}

archive_name() {
	printf 'syncctl_%s_linux_%s.tar.gz\n' "${1#v}" "$(goarch)"
}

# fetch_release VERSION DIR downloads that release's archive for this
# host into DIR and verifies it.
fetch_release() {
	local version=$1 dir=$2 base archive sums
	archive=$(archive_name "$version")
	sums="syncctl_${version#v}_checksums.txt"
	base="https://github.com/$REPO/releases/download/$version"
	mkdir -p "$dir"
	say "downloading syncctl $version"
	curl -fsSL -o "$dir/$archive" "$base/$archive" || die "could not download $base/$archive"
	curl -fsSL -o "$dir/$sums" "$base/$sums" || die "could not download $base/$sums"
	verify_checksum "$dir" "$archive" "$sums"
	if command -v gh >/dev/null && gh auth status >/dev/null 2>&1; then
		gh attestation verify "$dir/$archive" --repo "$REPO" >/dev/null ||
			die "build provenance attestation does not verify for $archive"
		say "checksum and build provenance verified"
	else
		say "checksum verified (install and log in to gh to also verify build provenance)"
	fi
}

# extract_archive ARCHIVE DIR unpacks the binary and the unit into DIR.
extract_archive() {
	local archive=$1 dir=$2
	mkdir -p "$dir"
	tar -tzf "$archive" | grep -x 'deploy/syncctl.service' >/dev/null ||
		die "$(basename "$archive") contains no deploy/syncctl.service; this release predates the setup script"
	tar -xzf "$archive" -C "$dir" syncctl deploy/syncctl.service
}

# install_if_changed SRC DEST MODE prints "changed" when it replaced DEST.
install_if_changed() {
	local src=$1 dest=$2 mode=$3
	if [[ -f $dest ]] && cmp -s "$src" "$dest"; then
		return
	fi
	install -m "$mode" "$src" "$dest.new"
	mv -f "$dest.new" "$dest"
	echo changed
}

ensure_user() {
	if ! id -u "$SVC_USER" >/dev/null 2>&1; then
		say "creating system user $SVC_USER"
		useradd --system --user-group --home-dir "$SVC_HOME" --create-home --shell /usr/sbin/nologin "$SVC_USER"
	fi
	# The service user owns its home, so everything below it is done as
	# that user: root following a planted symlink here would hand the
	# user whatever the link points at.
	if ! runuser -u "$SVC_USER" -- test -f "$SVC_HOME/.ssh/id_ed25519"; then
		say "creating an SSH key for $SVC_USER"
		runuser -u "$SVC_USER" -- mkdir -p -m 0700 "$SVC_HOME/.ssh"
		runuser -u "$SVC_USER" -- ssh-keygen -q -t ed25519 -N '' -C "$SVC_USER@$(hostname)" -f "$SVC_HOME/.ssh/id_ed25519"
	fi
	install -d -m 0750 -o root -g "$SVC_USER" "$ETC_DIR"
}

has_tty() {
	{ : </dev/tty; } 2>/dev/null
}

ask_yes() {
	local answer
	has_tty || return 1
	printf '%s [y/N] ' "$1" >/dev/tty
	read -r answer </dev/tty || return 1
	[[ $answer == [yY] || $answer == [yY][eE][sS] ]]
}

# config_env_vars FILE prints every ${VAR} the config references, once,
# in order of first use. Commented-out lines do not count.
config_env_vars() {
	# shellcheck disable=SC2016 # matches a literal ${VAR}
	{ grep -v '^[[:space:]]*#' "$1" | grep -o '\${[A-Z_][A-Z0-9_]*}' || true; } |
		sed 's/^\${\(.*\)}$/\1/' | awk '!seen[$0]++'
}

# ssh_endpoints FILE prints "host port" for every ssh_host in the config.
ssh_endpoints() {
	local raw host port
	sed -n 's/^[[:space:]]*-\{0,1\}[[:space:]]*ssh_host:[[:space:]]*//p' "$1" |
		while IFS= read -r raw; do
			raw=${raw%"${raw##*[![:space:]]}"}
			raw=${raw#[\"\']}
			raw=${raw%[\"\']}
			raw=${raw##*@}
			if [[ $raw == \[*\]* ]]; then
				host=${raw#\[}
				host=${host%%\]*}
				port=${raw##*\]}
				port=${port#:}
			elif [[ $raw == *:* ]]; then
				host=${raw%:*}
				port=${raw##*:}
			else
				host=$raw
				port=""
			fi
			[[ -n $host && $host != -* ]] || continue
			printf '%s %s\n' "$host" "${port:-22}"
		done | awk '!seen[$0]++'
}

# write_env_file FILE NAME VALUE [NAME VALUE ...] writes a private
# EnvironmentFile. Inside double quotes, backslash-escaping \ " $ and `
# means the same to systemd and to bash, so the service and this script
# read the same value.
write_env_file() {
	local file=$1 name value
	shift
	rm -f "$file.new"
	(umask 077 && : >"$file.new")
	while (($#)); do
		name=$1 value=$2
		shift 2
		if [[ $value == *$'\n'* ]]; then
			rm -f "$file.new"
			die "the value for $name contains a newline, which an environment file cannot hold"
		fi
		value=${value//\\/\\\\}
		value=${value//\"/\\\"}
		value=${value//\$/\\\$}
		value=${value//\`/\\\`}
		printf '%s="%s"\n' "$name" "$value" >>"$file.new"
	done
	mv -f "$file.new" "$file"
}

add_known_hosts_setting() {
	local file=$1
	grep -qx "[[:space:]]*known_hosts_file:[[:space:]]*$KNOWN_HOSTS" "$file" && return 0
	if grep -q '^ssh:' "$file"; then
		warn "$file already has an ssh: section; add 'known_hosts_file: $KNOWN_HOSTS' to it yourself"
		return 1
	fi
	printf '\nssh:\n  known_hosts_file: %s\n' "$KNOWN_HOSTS" >>"$file"
}

with_env() {
	(
		set -a
		# shellcheck source=/dev/null
		. "$ENV_FILE"
		set +a
		"$@"
	)
}

prompt_secrets() {
	local pairs=() name value
	while IFS= read -r name; do
		while :; do
			printf '%s (input hidden): ' "$name" >/dev/tty
			IFS= read -rs value </dev/tty || die "no input for $name"
			printf '\n' >/dev/tty
			[[ -n $value ]] && break
			printf 'an empty value is not allowed\n' >/dev/tty
		done
		pairs+=("$name" "$value")
	done < <(config_env_vars "$CONFIG")
	write_env_file "$ENV_FILE" "${pairs[@]}"
}

pin_host_keys() {
	local scan=$TMP/known_hosts host port
	[[ -f $KNOWN_HOSTS ]] && return 0
	: >"$scan"
	while read -r host port; do
		ssh-keyscan -T 10 -p "$port" "$host" </dev/null >>"$scan" 2>/dev/null ||
			warn "could not fetch the host key of $host:$port"
	done < <(ssh_endpoints "$CONFIG")
	if [[ ! -s $scan ]]; then
		warn "no host keys collected; ssh will trust them on first use (see SECURITY.md)"
		return 0
	fi
	say "host key fingerprints of the configured SSH hosts:"
	ssh-keygen -lf "$scan"
	printf 'Compare them with ssh-keygen -lf /etc/ssh/ssh_host_ed25519_key.pub on each host.\n'
	if ask_yes "Do these fingerprints match?"; then
		install -m 0644 "$scan" "$KNOWN_HOSTS"
		add_known_hosts_setting "$CONFIG" || true
		say "host keys pinned in $KNOWN_HOSTS"
	else
		warn "host keys not pinned; ssh will trust them on first use (see SECURITY.md)"
	fi
}

# configure brings an unconfigured host to a running service. It returns
# non-zero when it stops early, which leaves the service disabled.
configure() {
	if [[ ! -f $CONFIG ]]; then
		if ! has_tty; then
			say "no $CONFIG yet; run it interactively to configure syncctl"
			return 1
		fi
		say "creating $CONFIG; secrets are asked for afterwards"
		"$BIN" init -o "$CONFIG" </dev/tty >/dev/tty || die "syncctl init failed"
	fi
	# The service runs as $SVC_USER and must read the config, which holds
	# no secrets, however it was created.
	chown "root:$SVC_USER" "$CONFIG"
	chmod 0640 "$CONFIG"
	if [[ ! -f $ENV_FILE ]]; then
		if ! has_tty; then
			say "no $ENV_FILE yet; run it interactively to enter the secrets"
			return 1
		fi
		say "enter the secrets $CONFIG references; they go to $ENV_FILE (root only)"
		prompt_secrets
	fi
	pin_host_keys
	with_env "$BIN" config-validate -c "$CONFIG" ||
		die "the configuration is invalid; fix $CONFIG or $ENV_FILE and run install.sh again"
	say "configuration is valid"
	if ! with_env runuser -u "$SVC_USER" -- "$BIN" doctor -c "$CONFIG"; then
		if ! ask_yes "doctor reported problems. Start the service anyway?"; then
			say "service not started; fix the problems above and run install.sh again"
			return 1
		fi
	fi
	systemctl enable --now syncctl
	say "syncctl is running"
}

main() {
	local version="" archive="" changed=""
	while (($#)); do
		case $1 in
		--version) version=${2:?--version needs a value such as v1.3.0}; shift 2 ;;
		--archive) archive=${2:?--archive needs a file}; shift 2 ;;
		-h | --help) usage; exit 0 ;;
		*) die "unknown argument: $1 (see --help)" ;;
		esac
	done
	[[ -z $archive || -z $version ]] || die "use either --version or --archive, not both"

	preflight "$([[ -z $archive ]] && echo yes || echo no)"
	TMP=$(mktemp -d)
	trap 'rm -rf "$TMP"' EXIT

	if [[ -n $archive ]]; then
		[[ -f $archive ]] || die "no such archive: $archive"
		warn "installing from a local archive; its checksum is not verified"
	else
		[[ -n $version ]] || version=$(latest_version)
		[[ $version == v* ]] || version=v$version
		fetch_release "$version" "$TMP"
		archive=$TMP/$(archive_name "$version")
	fi
	extract_archive "$archive" "$TMP/x"

	ensure_user
	changed+=$(install_if_changed "$TMP/x/syncctl" "$BIN" 0755)
	changed+=$(install_if_changed "$TMP/x/deploy/syncctl.service" "$UNIT" 0644)
	say "installed $("$BIN" version 2>/dev/null | head -n1)"

	systemctl daemon-reload
	if systemctl is-enabled --quiet syncctl 2>/dev/null; then
		if [[ -n $changed ]]; then
			systemctl restart syncctl
			say "restarted the syncctl service"
		fi
	else
		configure || true
	fi

	cat <<MSG

syncctl's SSH public key:

  $(runuser -u "$SVC_USER" -- cat "$SVC_HOME/.ssh/id_ed25519.pub")
MSG
	if systemctl is-enabled --quiet syncctl 2>/dev/null; then
		printf '\nLogs: journalctl -u syncctl -f    Metrics: metrics.addr in %s\n' "$CONFIG"
		return
	fi
	cat <<MSG

Before syncctl can run as a service:
  1. Add the key above to authorized_keys on the primary and on this
     secondary, and install the sudoers allowlist from SECURITY.md there.
  2. Bootstrap PostgreSQL on this secondary as a streaming replica. This
     DELETES its data directory. See "Step 5" in
     https://github.com/$REPO/blob/main/docs/testing-guide.md
  3. Run install.sh again. Its doctor run also checks that both sites
     share their secrets; when it passes, the service starts.
MSG
}

if [[ ${BASH_SOURCE[0]:-$0} == "$0" ]]; then
	main "$@"
fi
