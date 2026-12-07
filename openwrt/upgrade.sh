#!/bin/sh
# NaiLink one-click upgrade for an already-installed router.
#
# Downloads the two packages of the target release, verifies them against
# the release's SHA256SUMS, installs them, and reboots. The reboot is the
# point: a service restart in the same boot can collide with the previous
# instance's network-namespace state, while a fresh boot always starts
# clean. For a first-time install use install.sh instead.
#
# Usage: sh upgrade.sh [version]   e.g. sh upgrade.sh 0.6.95
# With no argument the latest openwrt-v* release is used.
# Mirrors: NAILINK_MIRROR may hold space-separated mirror prefixes tried
# in order before the direct route (default: ghfast.top, then gh-proxy.com).

REPO="czw12599/NaiLink"
MIRRORS=${NAILINK_MIRROR:-"https://ghfast.top https://gh-proxy.com"}

say() { printf '%s\n' "NaiLink upgrade: $*"; }
die() { say "ERROR: $*"; exit 1; }

fetch() {
	# fetch <url> <output>
	f_url=$1; f_out=$2
	for f_mirror in $MIRRORS; do
		if fetch_once "${f_mirror%/}/$f_url" "$f_out"; then return 0; fi
	done
	fetch_once "$f_url" "$f_out"
}

fetch_once() {
	# fetch_once <url> <output>
	if command -v uclient-fetch >/dev/null 2>&1; then
		uclient-fetch -q -O "$2" "$1" 2>/dev/null && [ -s "$2" ] && return 0
	fi
	if command -v curl >/dev/null 2>&1; then
		curl -fsSL -o "$2" "$1" 2>/dev/null && [ -s "$2" ] && return 0
	fi
	if command -v wget >/dev/null 2>&1; then
		wget -q -O "$2" "$1" 2>/dev/null && [ -s "$2" ] && return 0
	fi
	rm -f "$2"
	return 1
}

# --- Resolve target version -------------------------------------------------
version=${1:-}
case "$version" in
	"") ;;
	openwrt-v*) version=${version#openwrt-v} ;;
esac

workdir="/tmp/nailink-upgrade.$$"
mkdir -p "$workdir" || die "cannot create $workdir"
trap 'rm -rf "$workdir"' EXIT

if [ -z "$version" ]; then
	say "resolving the latest release..."
	fetch "https://github.com/$REPO/releases.atom" "$workdir/releases.atom" \
		|| die "cannot fetch the release list"
	version=$(grep -o 'releases/tag/openwrt-v[0-9][0-9.]*' "$workdir/releases.atom" \
		| head -1 | sed 's|.*openwrt-v||')
	[ -n "$version" ] || die "no openwrt-v release found"
fi
tag="openwrt-v$version"
say "target version: $version"

# --- Detect package format and architecture ---------------------------------
if command -v apk >/dev/null 2>&1; then
	format=apk
	arch=$(cat /etc/apk/arch 2>/dev/null || uname -m)
else
	format=ipk
	arch=$(uname -m)
fi
core_pkg="daed-router-$version-$arch.$format"
luci_pkg="luci-app-daed-router-$version.$format"
base="https://github.com/$REPO/releases/download/$tag"

# --- Already on the target version? ------------------------------------------
installed=$(apk info daed-router 2>/dev/null | head -1 | grep -o '[0-9][0-9.]*-r[0-9]*' | head -1)
if [ "$installed" = "$version-r1" ]; then
	say "daed-router $version-r1 is already installed; nothing to do."
	exit 0
fi

# --- Download and verify ------------------------------------------------------
say "downloading $core_pkg"
fetch "$base/$core_pkg" "$workdir/$core_pkg" || die "download failed: $core_pkg"
say "downloading $luci_pkg"
fetch "$base/$luci_pkg" "$workdir/$luci_pkg" || die "download failed: $luci_pkg"
say "downloading SHA256SUMS"
fetch "$base/SHA256SUMS" "$workdir/SHA256SUMS" || die "download failed: SHA256SUMS"

for pkg in "$core_pkg" "$luci_pkg"; do
	want=$(awk -v n="$pkg" '$2 == n {print $1}' "$workdir/SHA256SUMS" | head -1)
	[ -n "$want" ] || die "$pkg is not listed in SHA256SUMS (wrong architecture?)"
	got=$(sha256sum "$workdir/$pkg" | awk '{print $1}')
	[ "$got" = "$want" ] || die "checksum mismatch for $pkg; refusing to install"
	say "verified $pkg"
done

# --- Install ------------------------------------------------------------------
say "installing (a service-start failure below is expected; the reboot fixes it)"
if [ "$format" = apk ]; then
	apk add --allow-untrusted "$workdir/$core_pkg" "$workdir/$luci_pkg" \
		|| die "apk add failed; nothing was rebooted"
else
	opkg install "$workdir/$core_pkg" "$workdir/$luci_pkg" \
		|| die "opkg install failed; nothing was rebooted"
fi

say "installed $version. Rebooting in 10 seconds (Ctrl+C to cancel)..."
sync
sleep 10
reboot
