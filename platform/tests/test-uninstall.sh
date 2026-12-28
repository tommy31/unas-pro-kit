#!/bin/bash
# Test uninstall.sh. The storage is real: a btrfs pool on a loop device, laid out like the NAS. The system
# commands that would change the host (systemctl, nginx, targetctl, rmmod, apt-get, dpkg-query) are fakes
# that record their calls. Each case runs a copy of the script pointed at its own temporary root.
# Usage (it mounts file systems, so run it in a privileged, disposable container):
#   docker run --rm --privileged -v "$PWD:/repo:ro" debian:trixie bash /repo/platform/tests/test-uninstall.sh
set -uo pipefail

NAS=$(cd "$(dirname "$0")/../nas" && pwd)
UUID=11111111-2222-3333-4444-555555555555
IMAGE=/var/tmp/unas-iscsi-test-pool.img
CHECK=/run/unas-iscsi-test-check
PACKAGES="targetcli-fb python3-rtslib-fb python3-configshell-fb python3-pyparsing python3-pyudev python3-six"
UNITS="unas-kit-repair.service unas-kit-update.path unas-kit-update.service unas-kit-nginx.service unas-kit-drive-watch.path unas-kit-stop-snapshot.service unas-kit-drive-watch.service unas-kitd.service unas-iscsi-backup.path unas-iscsi-backup.service unas-iscsi-modules.service mnt-iscsi.mount"
LOOP=
failures=0

# Report one expectation and count it when it fails.
check() {
    local label=$1
    shift
    if "$@"; then
        echo "ok   $label"
    else
        echo "FAIL $label"
        failures=$((failures + 1))
    fi
}

# Install the file system tools the test needs.
install_tools() {
    apt-get update -qq > /dev/null || return 1
    apt-get install -y -qq --no-install-recommends btrfs-progs e2fsprogs > /dev/null
}

# Make the test pool: one btrfs file system whose subvolume @unifi is the Drive volume, as on the NAS.
make_pool() {
    truncate -s 512M "$IMAGE" || return 1
    LOOP=$(losetup -f --show "$IMAGE") || return 1
    mkfs.btrfs -q -f -U "$UUID" "$LOOP" || return 1
    mount "$LOOP" "$CHECK" || return 1
    btrfs subvolume create "$CHECK/@unifi" > /dev/null || return 1
    echo "data of Drive" > "$CHECK/@unifi/drive-file" || return 1
    umount "$CHECK"
}

# Unmount every mount of the test pool and release its loop device, which belongs to the host kernel.
release() {
    local target
    [ -n "$LOOP" ] || return 0
    while read -r target; do
        umount "$target"
    done < <(findmnt -rn -S "$LOOP" -o TARGET)
    losetup -d "$LOOP"
}

# Write one fake command that records its call, then runs the given shell lines.
fake() {
    local name=$1
    shift
    { printf '#!/bin/sh\necho "%s $*" >> "%s"\n' "$name" "$CALLS"; printf '%s\n' "$@"; } > "$BIN/$name"
    chmod 755 "$BIN/$name"
}

# Start a case: the root of a NAS with the integration installed and running, its fake commands,
# and a copy of uninstall.sh that only knows this root. The pool is not mounted yet.
new_case() {
    local unit name
    ROOT=$(mktemp -d)
    BASE=$ROOT/persistent/unas-kit
    UNITDIR=$ROOT/etc/systemd/system
    NGINX_DIR=$ROOT/data/unifi-core/config/http
    CONFIGFS=$ROOT/sys/kernel/config/target
    VOLUME=$ROOT/volume/$UUID
    LUN_MOUNT=$ROOT/mnt/iscsi
    CALLS=$ROOT/calls
    STATE=$ROOT/state
    BIN=$ROOT/bin
    mkdir -p "$BASE/ui" "$UNITDIR/rtslib-fb-targetctl.service.d" "$UNITDIR/unas-kitd.service.d" "$NGINX_DIR" "$VOLUME" "$LUN_MOUNT" "$STATE" "$BIN" \
        "$ROOT/etc/rtslib-fb-target/backup" "$ROOT/root/.targetcli" "$ROOT/sys/module/ext4" "$ROOT/run" \
        "$CONFIGFS/iscsi/iqn.2026-12.lan.unas:t1/tpgt_1/acls/iqn.2026-12.lan.host:a"
    printf 'POOL_UUID=%s\n' "$UUID" > "$BASE/settings.env"
    touch "$BASE/install.sh" "$BASE/ui/unas-kitd" "$BASE/ui/throughput.json" "$BASE/saveconfig.json" \
        "$ROOT/etc/rtslib-fb-target/saveconfig.json" "$UNITDIR/rtslib-fb-targetctl.service.d/10-unas-iscsi.conf" \
        "$UNITDIR/unas-kitd.service.d/10-csi.conf" \
        "$UNITDIR/ssh.service" "$NGINX_DIR/shared-runnable-drive.conf"
    for unit in $UNITS; do
        touch "$UNITDIR/$unit"
    done
    for name in flag api csi; do
        touch "$NGINX_DIR/shared-runnable-iscsi-$name.conf"
    done
    touch "$NGINX_DIR/shared-runnable-kit-override.conf" "$NGINX_DIR/unas-kit-override.js" "$ROOT/run/unas-kit-nginx.state" "$ROOT/run/unas-kit-update.state"
    for name in target_core_mod target_core_file iscsi_target_mod; do
        mkdir "$ROOT/sys/module/$name"
    done
    echo "No active iSCSI Session for Initiator Endpoint: iqn.2026-12.lan.host:a" \
        > "$CONFIGFS/iscsi/iqn.2026-12.lan.unas:t1/tpgt_1/acls/iqn.2026-12.lan.host:a/info"
    # shellcheck disable=SC2086
    printf '%s\n' $PACKAGES > "$STATE/packages"
    : > "$CALLS"
    fake systemctl "if [ \"\$*\" = 'stop mnt-iscsi.mount' ] && [ ! -e '$STATE/mount-busy' ]; then umount '$LUN_MOUNT'; fi"
    fake nginx "if [ \"\$1\" = -t ] && [ -e '$STATE/nginx-broken' ]; then exit 1; fi"
    fake targetctl "if [ \"\$1\" = clear ] && [ ! -e '$STATE/targets-stuck' ] && [ -d '$CONFIGFS/iscsi/iqn.2026-12.lan.unas:t1' ]; then mv '$CONFIGFS/iscsi/iqn.2026-12.lan.unas:t1' '$ROOT/cleared-target'; fi"
    fake rmmod "[ ! -e '$STATE/module-busy' ] || exit 1" "rmdir '$ROOT/sys/module/'\"\$1\""
    fake dpkg-query "for last; do :; done" "grep -qx \"\$last\" '$STATE/packages' || exit 1" "printf 'install ok installed'"
    fake apt-get "if [ \"\$1\" = -s ]; then shift 2; for p; do echo \"Purg \$p [1.0]\"; done" \
        "  if [ -e '$STATE/apt-extra' ]; then echo 'Remv unifi-drive [4.6.4]'; fi; exit 0; fi" \
        ": > '$STATE/packages'" "mv '$BIN/targetctl' '$ROOT/targetctl.purged'"
    sed -e "s#/persistent/#$ROOT/persistent/#g" -e "s#/etc/#$ROOT/etc/#g" -e "s#/data/#$ROOT/data/#g" \
        -e "s#/sys/#$ROOT/sys/#g" -e "s#/mnt/iscsi#$ROOT/mnt/iscsi#g" -e "s#/root/#$ROOT/root/#g" \
        -e "s#=/volume/#=$ROOT/volume/#g" -e "s#=/run/unas-kit-#=$ROOT/run/unas-kit-#" \
        "$NAS/uninstall.sh" > "$ROOT/uninstall.sh"
}

# Mount the pool of the case as on a running NAS: the Drive volume, and the LUN storage holding one image.
mount_storage() {
    mount "$LOOP" "$CHECK" || return 1
    if [ ! -d "$CHECK/@iscsi" ]; then
        btrfs subvolume create "$CHECK/@iscsi" > /dev/null || return 1
    fi
    echo "LUN image" > "$CHECK/@iscsi/lun.img" || return 1
    umount "$CHECK" || return 1
    mount -o subvol=@unifi "$LOOP" "$VOLUME" || return 1
    mount -o subvol=@iscsi "$LOOP" "$LUN_MOUNT"
}

# Unmount what the case mounted, to leave the pool free for the next one.
unmount_storage() {
    local target
    for target in "$LUN_MOUNT" "$VOLUME"; do
        if mountpoint -q "$target"; then
            umount "$target"
        fi
    done
}

# Run the copy under test with the fake commands first in the PATH.
run_uninstall() {
    PATH="$BIN:$PATH" bash "$ROOT/uninstall.sh" "$@" > "$ROOT/output" 2>&1
    STATUS=$?
}

# Tell whether no command of the copy under test names a system path outside its root.
confined() { ! grep -qE "(^|[ =\"'])/(persistent|etc|data|sys|mnt|root|volume)(/|\$| )" < <(grep -v '^ *#' "$ROOT/uninstall.sh"); }

# Tell whether the script succeeded.
succeeded() { [ "$STATUS" -eq 0 ]; }

# Tell whether the script stopped with status 1 and an error naming the given text.
failed_with() { [ "$STATUS" -eq 1 ] && grep -q "ERROR: .*$1" "$ROOT/output"; }

# Tell whether this exact command line was run.
called() { grep -qxF -- "$1" "$CALLS"; }

# Tell whether no command line matches the expression.
never_called() { ! grep -qE -- "$1" "$CALLS"; }

# Tell whether the first command line was run before the second one.
before() {
    local first second
    first=$(grep -nxF -- "$1" "$CALLS" | head -n 1 | cut -d: -f1)
    second=$(grep -nxF -- "$2" "$CALLS" | head -n 1 | cut -d: -f1)
    [ -n "$first" ] && [ -n "$second" ] && [ "$first" -lt "$second" ]
}

# Tell whether the NAS is exactly as the case started: nothing stopped, removed or purged.
nothing_changed() {
    never_called "^(systemctl|rmmod|targetctl|nginx|apt-get purge)" && [ -e "$NGINX_DIR/shared-runnable-iscsi-flag.conf" ] \
        && [ -e "$UNITDIR/unas-kitd.service" ] && [ -e "$BASE/install.sh" ] && [ -e "$ROOT/etc/rtslib-fb-target/saveconfig.json" ]
}

# Tell whether no file of the integration is left outside the pool.
all_files_removed() {
    local unit
    for unit in $UNITS; do
        [ ! -e "$UNITDIR/$unit" ] || return 1
    done
    [ ! -e "$UNITDIR/rtslib-fb-targetctl.service.d" ] && [ ! -e "$UNITDIR/unas-kitd.service.d" ] && [ ! -e "$ROOT/etc/rtslib-fb-target" ] && [ ! -e "$ROOT/root/.targetcli" ] \
        && [ ! -e "$LUN_MOUNT" ] && [ ! -e "$BASE" ] && [ -z "$(find "$NGINX_DIR" -name '*iscsi*' -o -name '*kit-override*')" ] \
        && [ ! -e "$ROOT/run/unas-kit-nginx.state" ] && [ ! -e "$ROOT/run/unas-kit-update.state" ]
}

# Tell whether the three LIO modules are unloaded and no other module was touched.
modules_unloaded() { [ "$(ls "$ROOT/sys/module")" = ext4 ]; }

# Tell whether the script left neither its temporary mount point nor a mount on it.
no_leftover() { [ -z "$(find /run -maxdepth 1 -name 'unas-iscsi-top.*')" ] && ! grep -q 'unas-iscsi-top' < <(findmnt -rn -o TARGET); }

# Tell whether the pool device is mounted exactly this many times.
pool_mounted_times() { [ "$(findmnt -rn -S "$LOOP" -o TARGET | wc -l)" -eq "$1" ]; }

# Tell whether the pool still holds the LUN subvolume with its image, and the data of Drive.
luns_kept() {
    local result=1
    mount "$LOOP" "$CHECK" || return 1
    if grep -q "LUN image" "$CHECK/@iscsi/lun.img" 2>/dev/null && grep -q "data of Drive" "$CHECK/@unifi/drive-file"; then
        result=0
    fi
    umount "$CHECK"
    return "$result"
}

# Tell whether the LUN subvolume is gone from the pool while the data of Drive is still there.
luns_deleted() {
    local result=1
    mount "$LOOP" "$CHECK" || return 1
    if [ ! -e "$CHECK/@iscsi" ] && grep -q "data of Drive" "$CHECK/@unifi/drive-file"; then
        result=0
    fi
    umount "$CHECK"
    return "$result"
}

[ "$(id -u)" -eq 0 ] || { echo "run as root, in a privileged container (see the header)"; exit 2; }
[ -r "$NAS/uninstall.sh" ] || { echo "$NAS/uninstall.sh not found"; exit 2; }
export DEBIAN_FRONTEND=noninteractive
if ! command -v mkfs.btrfs > /dev/null; then
    install_tools || { echo "cannot install btrfs-progs and e2fsprogs"; exit 2; }
fi
trap release EXIT
mkdir -p "$CHECK"
make_pool || { echo "cannot make the test pool on a loop device: is the container privileged?"; exit 2; }

echo "== installed and running, LUNs kept"
new_case
check "copy under test writes nowhere outside its root" confined
mount_storage || { echo "cannot mount the test storage"; exit 2; }
run_uninstall --keep-luns
check "exit status 0" succeeded
check "no file of the integration left" all_files_removed
check "rule of Drive kept" test -e "$NGINX_DIR/shared-runnable-drive.conf"
check "unit of another service kept" test -e "$UNITDIR/ssh.service"
check "the unit that puts the rules back is disabled before nginx reloads" before "systemctl disable --now unas-kit-nginx.service" "nginx -s reload"
check "the watch on Drive is disabled before nginx reloads" before "systemctl disable --now unas-kit-drive-watch.path" "nginx -s reload"
check "nginx checked before it reloads" before "nginx -t" "nginx -s reload"
check "API service stopped" called "systemctl disable --now unas-kitd.service"
check "module loading disabled at boot" called "systemctl disable --now unas-iscsi-modules.service"
check "target restore disabled at boot" called "systemctl disable --now rtslib-fb-targetctl.service"
check "targets removed before the modules are unloaded" before "targetctl clear" "rmmod iscsi_target_mod"
check "iSCSI directory of configfs removed" test ! -e "$CONFIGFS/iscsi"
check "three modules unloaded, core last" before "rmmod target_core_file" "rmmod target_core_mod"
check "no other module touched" modules_unloaded
check "LUN storage unmounted" pool_mounted_times 1
check "systemd reloaded" called "systemctl daemon-reload"
check "the six packages purged" called "apt-get purge -y $PACKAGES"
check "LUN subvolume, its image and the data of Drive kept" luns_kept
check "says the LUNs were kept" grep -q "kept: the subvolume @iscsi" "$ROOT/output"
check "nothing left behind" no_leftover

echo "== run again on the uninstalled NAS"
: > "$CALLS"
run_uninstall --keep-luns
check "exit status 0" succeeded
check "nothing stopped, unloaded or purged a second time" never_called "^(systemctl disable|rmmod|targetctl|nginx|apt-get)"
unmount_storage

echo "== installed and running, LUNs deleted"
new_case
mount_storage || { echo "cannot mount the test storage"; exit 2; }
run_uninstall --delete-luns
check "exit status 0" succeeded
check "no file of the integration left" all_files_removed
check "nothing left behind" no_leftover
check "pool mounted once, by Drive only" pool_mounted_times 1
check "Drive volume still mounted" mountpoint -q "$VOLUME"
check "LUN subvolume deleted, data of Drive kept" luns_deleted
unmount_storage

echo "== LUNs deleted on a pool that has no LUN subvolume"
new_case
mount -o subvol=@unifi "$LOOP" "$VOLUME"
run_uninstall --delete-luns
check "succeeds, says there is no subvolume" grep -q "no subvolume @iscsi" "$ROOT/output"
check "nothing left behind" no_leftover
unmount_storage

echo "== script given on standard input, as over SSH"
new_case
PATH="$BIN:$PATH" bash -s -- --keep-luns < "$ROOT/uninstall.sh" > "$ROOT/output" 2>&1
STATUS=$?
check "exit status 0" succeeded
check "no file of the integration left" all_files_removed

echo "== NAS where nothing is installed"
new_case
mv "$UNITDIR" "$ROOT/units.moved"
mv "$NGINX_DIR" "$ROOT/nginx.moved"
mv "$CONFIGFS" "$ROOT/configfs.moved"
mv "$ROOT/sys/module" "$ROOT/modules.moved"
mv "$BIN/targetctl" "$ROOT/targetctl.moved"
: > "$STATE/packages"
run_uninstall --keep-luns
check "exit status 0" succeeded
check "nothing stopped, unloaded or purged" never_called "^(systemctl disable|systemctl stop|rmmod|nginx|apt-get)"

echo "== no argument"
new_case
run_uninstall
check "stops, gives the usage" failed_with "usage: uninstall.sh --keep-luns | --delete-luns"
check "nothing changed" nothing_changed

echo "== unknown argument"
new_case
run_uninstall --all
check "stops, names the argument" failed_with "unknown argument '--all'"
check "nothing changed" nothing_changed

echo "== both arguments"
new_case
run_uninstall --keep-luns --delete-luns
check "stops, gives the usage" failed_with "usage"
check "nothing changed" nothing_changed

echo "== not root"
new_case
fake id "echo 1000"
run_uninstall --keep-luns
check "stops" failed_with "must run as root"
check "nothing changed" nothing_changed

echo "== the S3 server is still installed"
new_case
touch "$UNITDIR/unas-s3.service"
run_uninstall --keep-luns
check "stops, names s3-uninstall.sh" failed_with "s3-uninstall.sh"
check "nothing changed" nothing_changed

echo "== the secrets vault is still installed"
for unit in unas-bao.service unas-secretsd.service; do
    new_case
    touch "$UNITDIR/$unit"
    run_uninstall --keep-luns
    check "$unit: stops, names secrets-uninstall.sh" failed_with "secrets-uninstall.sh"
    check "$unit: nothing changed" nothing_changed
done

echo "== an iSCSI host is connected"
new_case
printf 'InitiatorName: iqn.2026-12.lan.host:a\nSession State: TARG_SESS_STATE_LOGGED_IN\n' \
    > "$CONFIGFS/iscsi/iqn.2026-12.lan.unas:t1/tpgt_1/acls/iqn.2026-12.lan.host:a/info"
run_uninstall --delete-luns
check "stops, names the host" failed_with "iqn.2026-12.lan.host:a is connected"
check "nothing changed" nothing_changed

echo "== removing the packages would remove a package of Ubiquiti"
new_case
touch "$STATE/apt-extra"
run_uninstall --keep-luns
check "stops, names the package" failed_with "would also remove unifi-drive"
check "nothing changed" nothing_changed

echo "== LUNs to delete, settings missing"
new_case
mv "$BASE/settings.env" "$ROOT/settings.moved"
run_uninstall --delete-luns
check "stops, names deploy.sh" failed_with "deploy.sh"
check "nothing changed" nothing_changed

echo "== LUNs to delete, settings holding a shell command"
new_case
# shellcheck disable=SC2016 # the command substitution must reach the settings file unexpanded
printf 'POOL_UUID=$(touch %s/injected)\n' "$ROOT" > "$BASE/settings.env"
run_uninstall --delete-luns
check "stops" failed_with "not a pool identifier"
check "the command was not executed" test ! -e "$ROOT/injected"
check "nothing changed" nothing_changed

echo "== LUNs to delete, Drive volume not mounted"
new_case
run_uninstall --delete-luns
check "stops, suggests --keep-luns" failed_with "is not mounted.*--keep-luns"
check "nothing changed" nothing_changed
check "nothing left behind" no_leftover

echo "== nginx refuses its configuration without our rules"
new_case
touch "$STATE/nginx-broken"
run_uninstall --keep-luns
check "stops, gives the nginx command" failed_with "nginx -t"
check "nginx not reloaded" never_called "^nginx -s reload"
check "script and settings kept for a second run" test -e "$BASE/settings.env"

echo "== LUN storage still in use"
new_case
mount_storage || { echo "cannot mount the test storage"; exit 2; }
touch "$STATE/mount-busy"
run_uninstall --delete-luns
check "stops, says how to find what uses it" failed_with "still mounted.*fuser"
check "no module unloaded" never_called "^rmmod"
check "LUN subvolume and its image kept" luns_kept
check "script and settings kept for a second run" test -e "$BASE/settings.env"
unmount_storage

echo "== the targets cannot be removed from the kernel"
new_case
touch "$STATE/targets-stuck"
run_uninstall --keep-luns
check "stops, says to reboot and run again" failed_with "still holds iSCSI targets; reboot the NAS"
check "no module unloaded" never_called "^rmmod"
check "script and settings kept for a second run" test -e "$BASE/settings.env"

echo "== a module cannot be unloaded, then the NAS is rebooted"
new_case
touch "$STATE/module-busy"
run_uninstall --keep-luns
check "stops, says to reboot and run again" failed_with "reboot the NAS"
check "units kept until the modules are gone" test -e "$UNITDIR/unas-iscsi-modules.service"
check "script and settings kept for a second run" test -e "$BASE/settings.env"
mv "$STATE/module-busy" "$STATE/module-free"
rmdir "$ROOT"/sys/module/target_core_mod "$ROOT"/sys/module/target_core_file "$ROOT"/sys/module/iscsi_target_mod
run_uninstall --keep-luns
check "second run: exit status 0" succeeded
check "second run: no file of the integration left" all_files_removed

echo "== a unit an older version installed, that the script no longer names"
new_case
cp "$NAS/kit-installed.sh" "$BASE/"
printf '%s\n' unas-kitd.service mnt-iscsi.mount unas-old.service unas-gone-after-firmware.service > "$BASE/installed-units.platform"
touch "$UNITDIR/unas-old.service"
unmount_storage
mount_storage || { echo "cannot mount the test storage"; exit 2; }
run_uninstall --keep-luns
check "exit status 0" succeeded
check "the unit of the older version is stopped and disabled" grep -qx "systemctl disable --now unas-old.service" "$CALLS"
check "the unit of the older version is removed" test ! -e "$UNITDIR/unas-old.service"
check "no file of the integration left" all_files_removed
check "the mount of the LUNs is never disabled as a unit of an older version" bash -c "! grep -q 'disable --now mnt-iscsi.mount' '$CALLS'"
check "unit of another service kept" test -e "$UNITDIR/ssh.service"

echo "== a list of units that names something else than the kit"
new_case
cp "$NAS/kit-installed.sh" "$BASE/"
echo ssh.service > "$BASE/installed-units.platform"
run_uninstall --keep-luns
check "stops, names the line" failed_with "names 'ssh.service', which is not a unit of the kit"
check "nothing changed" nothing_changed
check "unit of another service kept" test -e "$UNITDIR/ssh.service"

echo "failures: $failures"
[ "$failures" -eq 0 ]
