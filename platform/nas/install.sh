#!/bin/bash
# Install the UNAS iSCSI boot integration from /persistent/unas-kit into systemd: kernel modules,
# target restore, the API service of the Drive iSCSI screens and its nginx rules.
# Usage: bash /persistent/unas-kit/install.sh
# Run create-lun-storage.sh once before the first install.
# Safe to run again, for example after a firmware update reset the root overlay.
set -euo pipefail

BASE=/persistent/unas-kit
SETTINGS=$BASE/settings.env
UNITDIR=/etc/systemd/system
DROPIN_DIR=$UNITDIR/rtslib-fb-targetctl.service.d
SAVECONFIG=/etc/rtslib-fb-target/saveconfig.json
UNITS="unas-iscsi-modules.service mnt-iscsi.mount unas-iscsi-backup.path unas-iscsi-backup.service unas-kitd.service unas-kit-nginx.service unas-kit-drive-watch.path unas-kit-drive-watch.service unas-kit-stop-snapshot.service unas-kit-update.path unas-kit-update.service unas-kit-repair.service"
# What the service writes for itself, in the only directory of the kit it may write in. Before, these
# files were next to its binary.
STATE_FILES="throughput.json versions.json"
# Written by hand to open the volume API for Kubernetes: it repeats the command of the service.
CSI_DROPIN=$UNITDIR/unas-kitd.service.d/10-csi.conf
# What nginx-apply.sh installs: the rules, and the interface override that the extension rule serves.
NGINX_FILES="shared-runnable-iscsi-flag.conf shared-runnable-iscsi-api.conf shared-runnable-iscsi-logs.conf shared-runnable-kit-override.conf shared-runnable-iscsi-csi.conf"
UI_FILES="unas-kit-override.js unas-kit-override.js.sha256"
# Written by nginx-apply.sh: which rules nginx runs with.
NGINX_STATE=/run/unas-kit-nginx.state
# Started, never restarted: stopping rtslib-fb-targetctl.service clears every target from LIO.
# mnt-iscsi.mount is deliberately absent: it must only start through rtslib-fb-targetctl.service,
# after Ubiquiti's storage daemon has mounted the Drive volume.
# unas-kit-update.service is absent: its watch starts it when the Updates page asks for a release.
STARTED="unas-iscsi-modules.service unas-iscsi-backup.path unas-kit-drive-watch.path rtslib-fb-targetctl.service unas-kit-stop-snapshot.service unas-kit-update.path"
# Stateless: restarted so that a new binary or new nginx rules take effect.
RESTARTED="unas-kitd.service unas-kit-nginx.service"
# Enabled, never started here: it runs at boot, when a firmware update removed the LIO command line.
AT_BOOT="unas-kit-repair.service"
# The LIO command line and what it needs that the firmware does not hold: a firmware update removes
# them. Their files are kept here for kit-repair.sh, which installs them again without the network.
LIO_PACKAGES="targetcli-fb python3-rtslib-fb python3-configshell-fb python3-six python3-pyparsing python3-pyudev"
PACKAGES=$BASE/packages
APT_CACHE=/var/cache/apt/archives
DOWNLOAD_TIMEOUT=120

# Print an error with its remediation and stop.
fail() { echo "unas-kit: ERROR: $*" >&2; exit 1; }

# Print the value of one setting, read without executing the settings file.
setting() { sed -n "s/^$1=//p" "$SETTINGS" | tail -n 1; }

# Print the file of a package at this version, among those already kept or in the cache of apt.
package_file() {
    local file
    for file in "$PACKAGES/$1"_*.deb "$APT_CACHE/$1"_*.deb; do
        [ -f "$file" ] || continue
        if [ "$(dpkg-deb -f "$file" Version)" = "$2" ]; then
            printf '%s\n' "$file"
            return 0
        fi
    done
    return 1
}

# Keep the file of each LIO package installed, at its version, with its sum. A package of the list
# that is not installed is one the firmware does not need. The directory is replaced only when every
# file is there. Without it, a firmware update needs the steps by hand: that is a warning, not a stop,
# because an install must also succeed when the NAS has no network.
keep_packages() {
    local work name version file
    work=$(mktemp -d "$BASE/packages.new.XXXXXX") || return 1
    for name in $LIO_PACKAGES; do
        version=$(dpkg-query -W -f='${Version}' "$name" 2>/dev/null) || continue
        [ -n "$version" ] || continue
        if file=$(package_file "$name" "$version"); then
            cp "$file" "$work/" || { rm -rf -- "$work"; return 1; }
        else
            (cd "$work" && timeout "$DOWNLOAD_TIMEOUT" apt-get download -qq "$name=$version") || { rm -rf -- "$work"; return 1; }
        fi
    done
    (cd "$work" && sha256sum -- *.deb > SHA256SUMS) || { rm -rf -- "$work"; return 1; }
    rm -rf -- "$PACKAGES"
    mv "$work" "$PACKAGES"
}

[ "$(id -u)" -eq 0 ] || fail "must run as root"
[ -r "$BASE/kit-installed.sh" ] || fail "missing $BASE/kit-installed.sh; copy the files again with deploy.sh"
# shellcheck source=platform/nas/kit-installed.sh
. "$BASE/kit-installed.sh"
[ -r "$BASE/ui/MANIFEST" ] || fail "missing $BASE/ui/MANIFEST, the list of the files of this version; copy the files again with deploy.sh"
# A list that names anything but a file or a unit of the kit stops here, before anything changes.
files_listed "$BASE/ui/MANIFEST" > /dev/null
files_listed "$BASE/MANIFEST.installed" > /dev/null
units_recorded platform > /dev/null
[ -r "$SETTINGS" ] || fail "missing $SETTINGS; copy settings.env.example to settings.env and set POOL_UUID"
POOL_UUID=$(setting POOL_UUID)
[[ "$POOL_UUID" =~ ^[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}$ ]] \
    || fail "POOL_UUID in $SETTINGS is not a pool identifier; list them with: findmnt -rn -t btrfs -o TARGET | grep '^/volume/'"
DRIVE_VOLUME=/volume/$POOL_UUID
# Starting the iSCSI stack mounts the pool device a second time, which is only safe once Drive has its volume.
mountpoint -q "$DRIVE_VOLUME" || fail "Drive volume $DRIVE_VOLUME is not mounted; check POOL_UUID, or fix the NAS storage first"
# The mount unit finds the pool by its file system identifier, which Drive also uses as the volume name.
[ "$(findmnt -no UUID "$DRIVE_VOLUME")" = "$POOL_UUID" ] \
    || fail "the file system mounted on $DRIVE_VOLUME does not carry the identifier $POOL_UUID; this storage layout is not supported"
subvolumes=$(btrfs subvolume list -a "$DRIVE_VOLUME") || fail "cannot list the subvolumes of $DRIVE_VOLUME"
grep -q '/@iscsi$' <<<"$subvolumes" || fail "no @iscsi subvolume in the pool; run: bash $BASE/create-lun-storage.sh"
[ -d "$BASE/modules/$(uname -r)" ] || fail "no modules for kernel $(uname -r) in $BASE/modules; rebuild them with build.sh"
[ -r "$BASE/load-modules.sh" ] || fail "missing $BASE/load-modules.sh"
[ -r "$BASE/nginx-apply.sh" ] || fail "missing $BASE/nginx-apply.sh"
[ -x "$BASE/ui/unas-kitd" ] || fail "missing or not executable: $BASE/ui/unas-kitd; copy the service binary again"
[ -r "$BASE/ui/lio_apply.py" ] || fail "missing $BASE/ui/lio_apply.py"
[ -r "$BASE/release-key.pub" ] || fail "missing $BASE/release-key.pub, the key that verifies a release before it is installed; copy the files again with deploy.sh"
for file in $NGINX_FILES; do
    [ -r "$BASE/nginx/$file" ] || fail "missing $BASE/nginx/$file"
done
for file in $UI_FILES; do
    [ -r "$BASE/ui/$file" ] || fail "missing $BASE/ui/$file; build the interface override (node platform/ui/build.js) and run deploy.sh again"
done
command -v targetctl >/dev/null || fail "targetctl not found; run: apt-get install --no-install-recommends targetcli-fb"
for unit in $UNITS 10-unas-iscsi.conf; do
    [ -r "$BASE/units/$unit" ] || fail "missing $BASE/units/$unit"
done

# What the version before had and this one no longer has goes first: its files here, its units below.
remove_files_left

# The units are templates: the pool identifier is written into them here.
for unit in $UNITS; do
    sed "s/@POOL_UUID@/$POOL_UUID/g" "$BASE/units/$unit" | install -m 0644 /dev/stdin "$UNITDIR/$unit"
done
install -d -m 0755 "$DROPIN_DIR" /mnt/iscsi
install -m 0644 "$BASE/units/10-unas-iscsi.conf" "$DROPIN_DIR/10-unas-iscsi.conf"

# rtslib creates its directory without the search bit, which the API service needs to save a change.
install -d -m 0700 /etc/rtslib-fb-target /etc/rtslib-fb-target/backup
# After a firmware update /etc is reset: bring back the last saved target configuration.
if [ ! -e "$SAVECONFIG" ] && [ -r "$BASE/saveconfig.json" ]; then
    install -m 0600 "$BASE/saveconfig.json" "$SAVECONFIG"
    echo "unas-kit: restored $SAVECONFIG from $BASE"
fi

# The state of the service moves out of the directory of its binary, where it no longer writes.
# The service is stopped first: it writes its throughput when it stops.
install -d -m 0700 "$BASE/state"
for file in $STATE_FILES; do
    [ -e "$BASE/ui/$file" ] || continue
    systemctl stop unas-kitd.service
    mv -f "$BASE/ui/$file" "$BASE/state/$file"
done
if [ -e "$CSI_DROPIN" ]; then
    sed -i "s#$BASE/ui/throughput.json#$BASE/state/throughput.json#" "$CSI_DROPIN"
fi

# shellcheck disable=SC2086
remove_units_left platform $UNITS
systemctl daemon-reload
# shellcheck disable=SC2086
record_units platform $UNITS
record_files
# shellcheck disable=SC2086
systemctl enable $STARTED $RESTARTED $AT_BOOT
# shellcheck disable=SC2086
systemctl start $STARTED
systemctl restart unas-kitd.service
if [ -e "$SAVECONFIG" ]; then
    systemctl start unas-iscsi-backup.service
fi
# Last: its rules lead to the service restarted above, and its failure leaves the rest installed.
systemctl restart unas-kit-nginx.service \
    || fail "installed, but nginx runs without some rules of the kit; see $NGINX_STATE and: journalctl -u unas-kit-nginx.service"
if keep_packages; then
    echo "unas-kit: kept the packages of the LIO command line in $PACKAGES, for the repair after a firmware update"
else
    echo "unas-kit: WARNING: could not keep the packages of the LIO command line in $PACKAGES; after a firmware update, run step 7 of docs/installation.md by hand. With the network, run this script again." >&2
fi
echo "unas-kit: installed. At boot, rtslib-fb-targetctl.service restores the targets and unas-kit-nginx.service puts the nginx rules back."
