#!/bin/bash
# Remove the optional secrets vault from the NAS: the units of OpenBao, of its data, of the Secrets API and of the restore,
# their binaries, the configuration of the vault and the nginx rule of the Secrets API.
# Usage: bash /persistent/unas-kit/secrets-uninstall.sh --keep-data | --delete-data
#   --keep-data    the subvolume @secrets of the pool, the key of the vault, its certificate, init.json and the
#                  token of the Secrets API stay: a later secrets-install.sh finds every secret again
#   --delete-data  they are removed, with the two users: every secret is lost, with no way back
# Nothing is changed if a check fails. Safe to run again after a failure. iSCSI, S3, Drive, SMB and NFS are not touched.
set -euo pipefail

BASE=/persistent/unas-kit
SETTINGS=$BASE/settings.env
UNITDIR=/etc/systemd/system
SECRETS=/persistent/unas-secrets
VAULT=$SECRETS/vault
SUBVOLUME=@secrets
STORE=/mnt/secrets
MOUNT_UNIT=mnt-secrets.mount
UNITS="unas-secrets-restore.path unas-secretsd.service unas-bao.service"
# Started by the path unit above, never enabled: it is only stopped and removed.
RESTORE_UNIT=unas-secrets-restore.service
# Set by main: the units an older version installed and that this script no longer names.
LEFT_UNITS=
NGINX_UNIT=unas-kit-nginx.service
USERS="unas-secrets unas-bao"
# What secrets-install.sh creates outside the directory of the vault, and that only --delete-data removes.
KEPT_FILES="init.json secretsd-token"
MODE=
DEVICE=
TOP=

# Print an informational line.
log() { echo "unas-secrets: $*"; }

# Print an error with its remediation and stop.
fail() { echo "unas-secrets: ERROR: $*" >&2; exit 1; }

# Print the value of one setting, read without executing the settings file.
setting() { sed -n "s/^$1=//p" "$SETTINGS" | tail -n 1; }

# Find the pool device before anything is changed, so that --delete-data cannot fail half-way.
check_storage() {
    local pool_uuid volume
    [ -r "$SETTINGS" ] || fail "missing $SETTINGS, needed by --delete-data to find the pool; copy the files again with deploy.sh"
    pool_uuid=$(setting POOL_UUID)
    [[ "$pool_uuid" =~ ^[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}$ ]] || fail "POOL_UUID in $SETTINGS is not a pool identifier"
    volume=/volume/$pool_uuid
    # The pool device is mounted a second time to delete the subvolume, which is only safe once Drive has its volume.
    mountpoint -q "$volume" || fail "Drive volume $volume is not mounted; fix the NAS storage first, or use --keep-data"
    [ "$(findmnt -no FSTYPE "$volume")" = btrfs ] || fail "$volume is not btrfs"
    DEVICE=$(findmnt -nvo SOURCE "$volume")
    [ -b "$DEVICE" ] || fail "cannot find the block device of $volume (got '$DEVICE')"
}

# Stop the services and the watch of the restore directory, keep them from starting at boot, and remove their units.
remove_units() {
    local unit removed=no
    if [ -e "$UNITDIR/$RESTORE_UNIT" ]; then
        systemctl stop "$RESTORE_UNIT" || fail "cannot stop $RESTORE_UNIT; nothing more was removed, check: systemctl status $RESTORE_UNIT"
        rm -f -- "$UNITDIR/$RESTORE_UNIT"
        removed=yes
    fi
    for unit in $UNITS $LEFT_UNITS; do
        [ -e "$UNITDIR/$unit" ] || continue
        systemctl disable --now "$unit" || fail "cannot stop $unit; nothing more was removed, check: systemctl status $unit"
        rm -f -- "$UNITDIR/$unit"
        removed=yes
    done
    [ "$removed" = yes ] || return 0
    systemctl daemon-reload
    log "vault and Secrets API stopped and removed from systemd"
}

# Unmount the data of the vault and remove their unit.
unmount_storage() {
    if mountpoint -q "$STORE"; then
        systemctl stop "$MOUNT_UNIT"
    fi
    if mountpoint -q "$STORE"; then
        fail "$STORE is still mounted; find what uses it with: fuser -vm $STORE, then run again"
    fi
    if [ -e "$UNITDIR/$MOUNT_UNIT" ]; then
        rm -f -- "$UNITDIR/$MOUNT_UNIT"
        systemctl daemon-reload
    fi
    if [ -d "$STORE" ]; then
        rmdir "$STORE"
    fi
}

# Have the unit of the kit apply the nginx rules again: without the unit of the Secrets API, its rule goes away.
withdraw_nginx_rule() {
    [ -e "$UNITDIR/$NGINX_UNIT" ] || return 0
    systemctl restart "$NGINX_UNIT" \
        || fail "the nginx rules of the kit could not be applied again; check: journalctl -u $NGINX_UNIT, then run again"
    log "nginx rule of the Secrets API withdrawn"
}

# Remove the binaries, the configuration and the restore directory: secrets-install.sh brings them back.
remove_programs() {
    rm -rf -- "${SECRETS:?}/bin" "${SECRETS:?}/restore"
    rm -f -- "$SECRETS/bao.hcl"
}

# Unmount and remove the temporary mount point, whatever happened before.
release_top() {
    [ -n "$TOP" ] || return 0
    if mountpoint -q "$TOP"; then
        umount "$TOP"
    fi
    rmdir "$TOP"
}

# Delete the subvolume that holds the data of the vault.
delete_subvolume() {
    TOP=$(mktemp -d /run/unas-secrets-top.XXXXXX)
    mount -o subvolid=5 "$DEVICE" "$TOP"
    if [ -d "$TOP/$SUBVOLUME" ]; then
        btrfs subvolume delete "$TOP/$SUBVOLUME" > /dev/null
        log "subvolume $SUBVOLUME deleted with every secret"
    else
        log "no subvolume $SUBVOLUME in the pool"
    fi
}

# Remove the key of the vault, its certificate, init.json, the token and the two users.
remove_keys() {
    local name user
    rm -rf -- "$VAULT"
    for name in $KEPT_FILES; do
        rm -f -- "$SECRETS/$name"
    done
    if [ -d "$SECRETS" ]; then
        rmdir "$SECRETS" || fail "$SECRETS holds files this integration did not create; move them away, then run again"
    fi
    for user in $USERS; do
        id -u "$user" >/dev/null 2>&1 || continue
        userdel "$user" || fail "cannot remove the user $user; check: userdel $user"
    done
    log "key of the vault and tokens removed"
}

# Check everything, then remove the vault and the Secrets API, and their data when asked to.
main() {
    [ $# -eq 1 ] || fail "usage: secrets-uninstall.sh --keep-data | --delete-data"
    case $1 in
        --keep-data|--delete-data) MODE=$1 ;;
        *) fail "usage: secrets-uninstall.sh --keep-data | --delete-data" ;;
    esac
    [ "$(id -u)" -eq 0 ] || fail "must run as root"
    # The units an older version installed for the vault, and that this script no longer names, are
    # stopped and removed with the others.
    if [ -r "$BASE/kit-installed.sh" ]; then
        # shellcheck source=platform/nas/kit-installed.sh
        . "$BASE/kit-installed.sh"
        # shellcheck disable=SC2086
        LEFT_UNITS=$(units_unknown secrets $UNITS "$RESTORE_UNIT" "$MOUNT_UNIT") || exit 1
    fi
    if [ "$MODE" = --delete-data ]; then
        check_storage
    fi
    trap release_top EXIT

    remove_units
    rm -f -- "$BASE/installed-units.secrets"
    unmount_storage
    withdraw_nginx_rule
    remove_programs
    if [ "$MODE" = --delete-data ]; then
        delete_subvolume
        remove_keys
        log "removed, with every secret of the vault."
    else
        log "removed. The secrets are still in the subvolume $SUBVOLUME of the pool, and their key in $VAULT; run $BASE/secrets-install.sh to serve them again."
    fi
}

main "$@"
