#!/bin/sh
# scopy: share one folder of this computer through a link.
#
# This script downloads the scopy program for this computer, checks it
# against the release's checksums, and runs it:
#
#   curl -fsSL https://raw.githubusercontent.com/bybrooklyn/scopy/main/get.sh | sh
#   curl -fsSL https://raw.githubusercontent.com/bybrooklyn/scopy/main/get.sh | sh -s -- ~/Shared --write
#
# It keeps the program in its cache folder and installs nothing else.

# Everything is inside main, so a download cut short runs nothing.
main() {
	set -eu
	repo="${SCOPY_REPO:-bybrooklyn/scopy}"

	case "$(uname -s)" in
	Linux) os=linux ;;
	Darwin) os=darwin ;;
	*)
		echo "scopy: this script is for Linux and macOS. On Windows, run this in PowerShell:" >&2
		echo "  irm https://raw.githubusercontent.com/$repo/main/get.ps1 | iex" >&2
		exit 1
		;;
	esac
	case "$(uname -m)" in
	x86_64 | amd64) arch=amd64 ;;
	aarch64 | arm64) arch=arm64 ;;
	*) die "there's no scopy build for $(uname -m) yet" ;;
	esac

	sha256 /dev/null >/dev/null # fail now, not inside $(...), if there's no checksum tool
	asset="scopy-$os-$arch"
	base="https://github.com/$repo/releases/latest/download"
	# The same folder scopy uses for cloudflared (Go's os.UserCacheDir).
	dir="${XDG_CACHE_HOME:-$HOME/.cache}/scopy"
	[ "$os" = darwin ] && dir="$HOME/Library/Caches/scopy"
	bin="$dir/scopy"
	mkdir -p "$dir"
	sums="$dir/checksums.txt.$$"
	tmp="$dir/scopy.download.$$"
	trap 'rm -f "$sums" "$tmp"' EXIT INT TERM

	fetch "$base/checksums.txt" "$sums" || die "couldn't download the checksums from $base"
	want=$(awk -v a="$asset" '$2 == a || $2 == "*" a { print $1 }' "$sums")
	[ -n "$want" ] || die "the latest release has no $asset"

	# Download only when the copy we have isn't the latest.
	if [ ! -x "$bin" ] || [ "$(sha256 "$bin")" != "$want" ]; then
		echo "Downloading scopy for $os/$arch..." >&2
		fetch "$base/$asset" "$tmp" || die "couldn't download $base/$asset"
		[ "$(sha256 "$tmp")" = "$want" ] || die "the download doesn't match its checksum; not running it"
		chmod +x "$tmp"
		mv -f "$tmp" "$bin"
	fi
	rm -f "$sums"
	trap - EXIT INT TERM

	# Under "curl | sh" stdin is this script, so hand scopy the terminal for
	# its questions. Without a terminal (CI, cron) run it as it is.
	if [ ! -t 0 ] && (exec </dev/tty) 2>/dev/null; then
		exec "$bin" "$@" </dev/tty
	fi
	exec "$bin" "$@"
}

die() {
	echo "scopy: $*" >&2
	exit 1
}

fetch() {
	if command -v curl >/dev/null 2>&1; then
		curl -fsSL --retry 2 -o "$2" "$1"
	elif command -v wget >/dev/null 2>&1; then
		wget -q -O "$2" "$1"
	else
		die "needs curl or wget"
	fi
}

sha256() {
	if command -v sha256sum >/dev/null 2>&1; then
		sha256sum "$1" | awk '{ print $1 }'
	elif command -v shasum >/dev/null 2>&1; then
		shasum -a 256 "$1" | awk '{ print $1 }'
	elif command -v openssl >/dev/null 2>&1; then
		openssl dgst -sha256 "$1" | awk '{ print $NF }'
	else
		die "needs sha256sum, shasum or openssl to check the download"
	fi
}

main "$@"
