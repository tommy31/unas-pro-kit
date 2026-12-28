#!/bin/bash
# Remove the UNAS iSCSI integration from the NAS: nginx rules, API service, targets, kernel modules,
# systemd units, packages, saved configuration and /persistent/unas-kit. Drive, SMB and NFS are not touched.
# Usage: bash /persistent/unas-kit/uninstall.sh --keep-luns | --delete-luns
#   --keep-luns    keep the @iscsi subvolume and the LUN images it holds
#   --delete-luns  delete the @iscsi subvolume: every LUN image is lost, with no way back
# Every iSCSI host must be disconnected first. Nothing is changed before all the checks have passed.
# Safe to run again after a failure.
set -euo pipefail

BASE=/persistent/unas-kit
SETTINGS=$BASE/settings.env
UNITDIR=/etc/systemd/system
DROPIN_DIR=$UNITDIR/rtslib-fb-targetctl.service.d
NGINX_DIR=/data/unifi-core/config/http
CONFIGFS=/sys/kernel/config/target
LOADED_MODULES=/sys/module
RTSLIB_DIR=/etc/rtslib-fb-target
TARGETCLI_HOME=/root/.targetcli
LUN_MOUNT=/mnt/iscsi
SUBVOLUME=@iscsi
# Put the nginx rules back after each nginx start and each update of Drive: disabled before the rules are removed.
NGINX_UNITS="unas-kit-drive-watch.path unas-kit-nginx.service"
# Next to the rules: the interface override that the extension rule serves. Elsewhere: the state nginx-apply.sh writes.
NGINX_OVERRIDE=unas-kit-override.js
NGINX_STATE=/run/unas-kit-nginx.state
# Written by an update asked from the Updates page: how far it went.
UPDATE_STATE=/run/unas-kit-update.state
# The watch of the updates comes first: once it is stopped, no update starts during the removal.
UNITS="unas-kit-repair.service unas-kit-update.path unas-kit-update.service unas-kit-stop-snapshot.service unas-kit-drive-watch.service unas-kitd.service unas-iscsi-backup.path unas-iscsi-backup.service unas-iscsi-modules.service"
# Unloaded in this order: each module is used by the ones before it.
MODULES="iscsi_target_mod target_core_file target_core_iblock target_core_mod"
PACKAGES="targetcli-fb python3-rtslib-fb python3-configshell-fb python3-pyparsing python3-pyudev python3-six"
MODE=
DEVICE=
TOP=
INSTALLED=

# Print an informational line.
log() { echo "unas-kit: $*"; }

# Print an error with its remediation and stop.
fail() { echo "unas-kit: ERROR: $*" >&2; exit 1; }

# Print the value of one setting, read without executing the settings file.
setting() { sed -n "s/^$1=//p" "$SETTINGS" | tail -n 1; }

# Stop when an iSCSI host is connected: removing its target would cut its disk under it.
check_no_host_connected() {
    local info
    for info in "$CONFIGFS"/iscsi/iqn.*/tpgt_*/acls/*/info; do
        [ -e "$info" ] || continue
        grep -q '^No active iSCSI Session' "$info" \
            || fail "the host $(basename "$(dirname "$info")") is connected; disconnect every iSCSI host, then run again"
    done
}

# Find which of our packages are installed, and stop if removing them would remove anything else.
check_packages() {
    local package removed
    for package in $PACKAGES; do
        if [ "$(dpkg-query -W -f='${Status}' "$package" 2>/dev/null)" = "install ok installed" ]; then
            INSTALLED="$INSTALLED $package"
        fi
    done
    [ -n "$INSTALLED" ] || return 0
    # shellcheck disable=SC2086
    removed=$(apt-get -s purge $INSTALLED | sed -n 's/^\(Purg\|Remv\) \([^ ]*\).*/\2/p') \
        || fail "cannot simulate the removal of the packages; run: apt-get -s purge$INSTALLED"
    for package in $removed; do
        [[ " $PACKAGES " == *" $package "* ]] \
            || fail "removing the iSCSI packages would also remove $package; nothing was changed, remove the packages by hand"
    done
}

# Find the pool device before anything is changed, so that --delete-luns cannot fail half-way.
check_lun_storage() {
    local pool_uuid volume
    [ -r "$SETTINGS" ] || fail "missing $SETTINGS, needed by --delete-luns to find the pool; copy the files again with deploy.sh"
    pool_uuid=$(setting POOL_UUID)
    [[ "$pool_uuid" =~ ^[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}$ ]] || fail "POOL_UUID in $SETTINGS is not a pool identifier"
    volume=/volume/$pool_uuid
    # The pool device is mounted a second time to delete the subvolume, which is only safe once Drive has its volume.
    mountpoint -q "$volume" || fail "Drive volume $volume is not mounted; fix the NAS storage first, or use --keep-luns"
    [ "$(findmnt -no FSTYPE "$volume")" = btrfs ] || fail "$volume is not btrfs"
    DEVICE=$(findmnt -nvo SOURCE "$volume")
    [ -b "$DEVICE" ] || fail "cannot find the block device of $volume (got '$DEVICE')"
}

# Disable and stop one of our units, when it is installed.
disable_unit() {
    if [ -e "$UNITDIR/$1" ]; then
        systemctl disable --now "$1"
    fi
}

# Remove every rule of the kit from the nginx of UniFi OS and make nginx forget them.
remove_nginx_rules() {
    local rule removed=no
    rm -f -- "$NGINX_STATE"
    for rule in "$NGINX_DIR"/shared-runnable-iscsi-*.conf "$NGINX_DIR/shared-runnable-kit-override.conf" "$NGINX_DIR/$NGINX_OVERRIDE"; do
        [ -e "$rule" ] || continue
        rm -f -- "$rule"
        removed=yes
    done
    [ "$removed" = yes ] || return 0
    nginx -t > /dev/null 2>&1 || fail "nginx refuses its configuration once the iSCSI rules are removed; run: nginx -t"
    nginx -s reload
    log "nginx rules removed: the iSCSI menu of Drive disappears at the next page load"
}

# Remove every target from the kernel and keep them from coming back at boot.
clear_targets() {
    command -v targetctl > /dev/null || return 0
    systemctl disable --now rtslib-fb-targetctl.service
    # Stopping the unit already clears LIO, but only if it was running.
    targetctl clear
    log "iSCSI targets removed from the kernel"
}

# Unmount the LUN storage.
unmount_lun_storage() {
    if mountpoint -q "$LUN_MOUNT"; then
        systemctl stop mnt-iscsi.mount
    fi
    if mountpoint -q "$LUN_MOUNT"; then
        fail "$LUN_MOUNT is still mounted; find what uses it with: fuser -vm $LUN_MOUNT, then run again"
    fi
}

# Unload the LIO modules, which nothing loads again once their unit is disabled.
unload_modules() {
    local module
    # The iSCSI directory of configfs keeps iscsi_target_mod in use, and only goes once it holds no target.
    if [ -d "$CONFIGFS/iscsi" ]; then
        rmdir "$CONFIGFS/iscsi" || fail "LIO still holds iSCSI targets; reboot the NAS (they are no longer restored at boot), then run again"
    fi
    for module in $MODULES; do
        [ -d "$LOADED_MODULES/$module" ] || continue
        rmmod "$module" || fail "cannot unload $module; reboot the NAS (the modules are no longer loaded at boot), then run again"
    done
}

# Remove our unit files, the drop-in added to the unit of the package, and the one that opens the volume API
# for Kubernetes: left behind, it would keep the service of a later installation from starting, for want of its token.
remove_units() {
    local unit
    rm -f -- "$UNITDIR/unas-kitd.service.d/10-csi.conf"
    if [ -d "$UNITDIR/unas-kitd.service.d" ]; then
        rmdir --ignore-fail-on-non-empty "$UNITDIR/unas-kitd.service.d"
    fi
    for unit in $NGINX_UNITS $UNITS mnt-iscsi.mount; do
        rm -f -- "$UNITDIR/$unit"
    done
    rm -f -- "$DROPIN_DIR/10-unas-iscsi.conf"
    if [ -d "$DROPIN_DIR" ]; then
        rmdir --ignore-fail-on-non-empty "$DROPIN_DIR"
    fi
    systemctl daemon-reload
}

# Remove the packages found by check_packages, with their configuration.
purge_packages() {
    [ -n "$INSTALLED" ] || return 0
    # shellcheck disable=SC2086
    DEBIAN_FRONTEND=noninteractive apt-get purge -y $INSTALLED > /dev/null
    log "packages removed:$INSTALLED"
}

# Unmount and remove the temporary mount point, whatever happened before.
release_top() {
    if mountpoint -q "$TOP"; then
        umount "$TOP"
    fi
    rmdir "$TOP"
}

# Delete the subvolume that holds the LUN images.
delete_lun_storage() {
    TOP=$(mktemp -d /run/unas-iscsi-top.XXXXXX)
    trap release_top EXIT
    mount -o subvolid=5 "$DEVICE" "$TOP"
    if [ -d "$TOP/$SUBVOLUME" ]; then
        btrfs subvolume delete "$TOP/$SUBVOLUME" > /dev/null
        log "subvolume $SUBVOLUME deleted with every LUN image"
    else
        log "no subvolume $SUBVOLUME in the pool"
    fi
}

# Remove the saved target configuration, the mount point and our own directory, this script included.
remove_files() {
    rm -rf -- "$RTSLIB_DIR" "$TARGETCLI_HOME"
    rm -f -- "$UPDATE_STATE"
    if [ -d "$LUN_MOUNT" ]; then
        rmdir "$LUN_MOUNT"
    fi
    cd /
    rm -rf -- "$BASE"
}

# Check everything, then remove the integration, from the Drive screens down to the files.
main() {
    [ $# -eq 1 ] || fail "usage: uninstall.sh --keep-luns | --delete-luns"
    case $1 in
        --keep-luns|--delete-luns) MODE=$1 ;;
        *) fail "unknown argument '$1'; usage: uninstall.sh --keep-luns | --delete-luns" ;;
    esac
    [ "$(id -u)" -eq 0 ] || fail "must run as root"
    # A unit an older version installed, and that this script no longer names, goes with the others.
    # After a first run that failed late, the directory of the kit and its lists are already gone.
    if [ -r "$BASE/kit-installed.sh" ]; then
        # shellcheck source=platform/nas/kit-installed.sh
        . "$BASE/kit-installed.sh"
        # shellcheck disable=SC2086
        UNITS="$UNITS $(units_unknown platform $NGINX_UNITS $UNITS mnt-iscsi.mount | tr '\n' ' ')" || exit 1
    fi
    # The optional S3 server keeps its scripts, its certificate and its key pairs in the directory removed below.
    [ ! -e "$UNITDIR/unas-s3.service" ] || fail "the S3 server is still installed; run: bash $BASE/s3-uninstall.sh, then run again"
    # The optional secrets vault keeps its scripts and the binary of its API in the directory removed below.
    [ ! -e "$UNITDIR/unas-bao.service" ] && [ ! -e "$UNITDIR/unas-secretsd.service" ] \
        || fail "the secrets vault is still installed; run: bash $BASE/secrets-uninstall.sh --keep-data or --delete-data, then run again"
    check_no_host_connected
    check_packages
    if [ "$MODE" = --delete-luns ]; then
        check_lun_storage
    fi

    local unit
    for unit in $NGINX_UNITS; do
        disable_unit "$unit"
    done
    remove_nginx_rules
    for unit in $UNITS; do
        disable_unit "$unit"
    done
    clear_targets
    unmount_lun_storage
    unload_modules
    remove_units
    purge_packages
    if [ "$MODE" = --delete-luns ]; then
        delete_lun_storage
    fi
    remove_files
    if [ "$MODE" = --keep-luns ]; then
        log "kept: the subvolume $SUBVOLUME of the pool and the LUN images it holds"
    fi
    log "uninstalled. Not touched: Drive, SMB, NFS, the SSH access and the apt index."
}

# The whole file is read before main runs, so the script can remove its own directory.
main "$@"
