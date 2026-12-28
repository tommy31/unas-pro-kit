#!/bin/bash
# Bring the iSCSI targets back after a firmware update of UniFi OS. Such an update keeps /etc, so the
# units of the kit and the saved targets, and /persistent; it removes the packages installed since, so
# the LIO command line, and no target is restored. This installs the packages install.sh kept in
# /persistent/unas-kit/packages, without the network, then runs install.sh.
# Run at each boot by unas-kit-repair.service, only when targetctl is missing. By hand:
#   bash /persistent/unas-kit/kit-repair.sh
# It does not build kernel modules: after a firmware that brings another kernel it stops and says so.
set -euo pipefail

BASE=/persistent/unas-kit
SETTINGS=$BASE/settings.env
PACKAGES=$BASE/packages
# How long the Drive volume may take to be mounted at boot, and dpkg to install six small packages.
VOLUME_WAIT=300
DPKG_TIMEOUT=600

# Print an error with its remediation and stop.
fail() { echo "unas-kit: ERROR: repair: $*" >&2; exit 1; }

# Print the value of one setting, read without executing the settings file.
setting() { sed -n "s/^$1=//p" "$SETTINGS" | tail -n 1; }

# Wait until Ubiquiti's storage daemon has mounted the Drive volume: the targets need it, and the
# package of the LIO command line starts them when it is installed.
wait_for_volume() {
    local volume=$1 waited=0
    until mountpoint -q "$volume"; do
        [ "$waited" -lt "$VOLUME_WAIT" ] || fail "the Drive volume $volume is not mounted after ${VOLUME_WAIT}s; fix the NAS storage, then run: bash $BASE/kit-repair.sh"
        sleep 5
        waited=$((waited + 5))
    done
}

# Print the packages kept, after checking each against the sums written when it was kept. A name
# that is not a package file directly in the directory stops the script.
packages_kept() {
    local name
    [ -r "$PACKAGES/SHA256SUMS" ] || fail "no packages kept in $PACKAGES; with the network, run: apt-get update && apt-get install -y --no-install-recommends targetcli-fb && bash $BASE/install.sh"
    while read -r _ name; do
        [[ $name =~ ^[A-Za-z0-9][A-Za-z0-9.+~_%-]*\.deb$ ]] || fail "$PACKAGES/SHA256SUMS names '$name', which is not a package file"
        [ -f "$PACKAGES/$name" ] && [ ! -L "$PACKAGES/$name" ] || fail "$PACKAGES/$name is missing or not a plain file"
        printf '%s\n' "$PACKAGES/$name"
    done < "$PACKAGES/SHA256SUMS"
    (cd "$PACKAGES" && sha256sum --quiet -c SHA256SUMS) >&2 || fail "a package kept in $PACKAGES does not match its sum; with the network, run: apt-get install -y --no-install-recommends targetcli-fb && bash $BASE/install.sh"
}

[ "$(id -u)" -eq 0 ] || fail "must run as root"
if command -v targetctl >/dev/null; then
    echo "unas-kit: repair: the LIO command line is installed, nothing to repair"
    exit 0
fi
[ -d "$BASE/modules/$(uname -r)" ] || fail "no modules for the kernel $(uname -r) in $BASE/modules: the firmware changed the kernel; build them again (docs/installation.md, steps 2, 3 and 6)"
[ -r "$BASE/load-modules.sh" ] || fail "missing $BASE/load-modules.sh"
[ -r "$BASE/install.sh" ] || fail "missing $BASE/install.sh"
[ -r "$SETTINGS" ] || fail "missing $SETTINGS"
POOL_UUID=$(setting POOL_UUID)
[[ "$POOL_UUID" =~ ^[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}$ ]] || fail "POOL_UUID in $SETTINGS is not a pool identifier"
kept=$(packages_kept) || exit 1
[ -n "$kept" ] || fail "$PACKAGES/SHA256SUMS lists no package"

echo "unas-kit: repair: the LIO command line is missing, as after a firmware update; installing the packages kept in $PACKAGES"
wait_for_volume "/volume/$POOL_UUID"
bash "$BASE/load-modules.sh" || fail "the kernel modules do not load; see: journalctl -t unas-iscsi"
# shellcheck disable=SC2086
DEBIAN_FRONTEND=noninteractive timeout "$DPKG_TIMEOUT" dpkg -i $kept \
    || fail "dpkg did not install the packages kept; with the network, run: apt-get install -y --no-install-recommends targetcli-fb && bash $BASE/install.sh"
bash "$BASE/install.sh" || fail "the packages are back, but install.sh failed; read its error above, then run: bash $BASE/install.sh"
echo "unas-kit: repair: done, the targets are restored"
