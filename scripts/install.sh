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
	if [[ -n $changed ]] && systemctl is-enabled --quiet syncctl 2>/dev/null; then
		systemctl restart syncctl
		say "restarted the syncctl service"
	fi

	cat <<MSG

syncctl's SSH public key (add it to authorized_keys on the primary and
on this secondary, together with the sudoers allowlist in SECURITY.md):

  $(runuser -u "$SVC_USER" -- cat "$SVC_HOME/.ssh/id_ed25519.pub")

MSG
	if ! systemctl is-enabled --quiet syncctl 2>/dev/null; then
		cat <<MSG
Next: create $CONFIG with 'syncctl init -o $CONFIG', put the secrets it
references into $ENV_FILE (root:root, mode 0600), then run
'systemctl enable --now syncctl'.
MSG
	fi
}

if [[ ${BASH_SOURCE[0]:-$0} == "$0" ]]; then
	main "$@"
fi
