#!/bin/bash
# Install and start the optional secrets vault of the NAS: OpenBao, the Secrets API of the Drive page
# (unas-secretsd) and its nginx rule. OpenBao is downloaded from its release page and checked against a pinned
# SHA-256. The vault keeps its data in the btrfs subvolume @secrets of the storage pool, and the key that opens
# them in /persistent/unas-secrets: it opens by itself at each start, and the disks of the pool alone give no secret.
# Usage: bash /persistent/unas-kit/secrets-install.sh
# Requires the kit installed by install.sh, the files copied by deploy.sh (unas-secretsd included), and
# Internet access from the NAS to github.com for the first run.
# The first run creates the subvolume, the key that opens the vault, the vault itself, its "kv" mount, and the
# token of the Secrets API. It writes the recovery key and the root token to init.json: move that file off the NAS.
# A later run keeps all of them, and restarts the two services.
# When the pool holds a vault and its key is not on this NAS (persistent partition lost or replaced), no key is
# created: the Secrets API is installed alone, and its page asks for the backup file to bring the key back.
# Nothing is created before every check has passed. Safe to run again, for example after a firmware update.
set -euo pipefail

BASE=/persistent/unas-kit
SETTINGS=$BASE/settings.env
UNITDIR=/etc/systemd/system
SECRETS=/persistent/unas-secrets
BIN=$SECRETS/bin
BAO=$BIN/bao
SECRETSD=$BIN/unas-secretsd
CONFIG=$SECRETS/bao.hcl
# Recovery key and root token of the vault, written once by the first run. Reserved to root.
INIT=$SECRETS/init.json
# Token of the Secrets API. Reserved to the user of that service.
TOKEN=$SECRETS/secretsd-token
# What the vault user owns on the persistent partition: the key that opens the data, the certificate and its key.
VAULT=$SECRETS/vault
SEAL_KEY=$VAULT/unseal.key
CERT=$VAULT/tls.crt
KEY=$VAULT/tls.key
# The data of the vault: a subvolume of the storage pool, next to the one Drive uses, mounted by a unit of its own.
SUBVOLUME=@secrets
STORE=/mnt/secrets
DATA=$STORE/data
# Where the Secrets API leaves an uploaded backup, and the units that take it from there as root.
RESTORE=$SECRETS/restore
RESTORE_PATH_UNIT=unas-secrets-restore.path
RESTORE_UNIT=unas-secrets-restore.service
MOUNT_UNIT=mnt-secrets.mount
VAULT_UNIT=unas-bao.service
API_UNIT=unas-secretsd.service
NGINX_UNIT=unas-kit-nginx.service
# Written by nginx-apply.sh: which rules nginx runs with.
NGINX_STATE=/run/unas-kit-nginx.state
VAULT_USER=unas-bao
API_USER=unas-secrets
BAO_VERSION=2.7.4
# SHA-256 of the archive below, as published in checksums.txt of the release.
BAO_SHA256=983ce6e4c9bc431d2f8767f72286bb4989859c3526ecc30c529d2c36a7c098b8
BAO_URL=https://github.com/openbao/openbao/releases/download/v$BAO_VERSION/openbao_${BAO_VERSION}_linux_arm64.tar.gz
# Megabytes the download needs on the persistent partition: the archive, the binary and its copy in place.
DOWNLOAD_SPACE=500
# Seconds given to the download of the archive (about 70 MB).
DOWNLOAD_TIMEOUT=600
# The vault and the Secrets API talk on the loopback. The unit of the API names the same addresses.
VAULT_PORT=8200
CLUSTER_PORT=8201
API_PORT=16092
export BAO_ADDR=http://127.0.0.1:$VAULT_PORT
# Name of the KV v2 mount, as the unit of the Secrets API names it.
MOUNT=kv
POLICY=unas-drive
# The Secrets API does not renew its token: the token is given ten years, and so is the limit of the vault.
TOKEN_PERIOD=87600h
CERT_DAYS=3650
# Seconds given to each service to answer after its start.
START_TIMEOUT=30
POOL_UUID=
DRIVE_VOLUME=
DEVICE=
SECRETS_HOSTS=
SECRETS_PORT=
LISTEN_ADDRESS=
SAN=
WORK=
TOP=
# "yes" when the pool holds a vault whose key is missing: the installation then waits for a backup.
WAITING=no

# Print an informational line.
log() { echo "unas-secrets: $*"; }

# Print an error with its remediation and stop.
fail() { echo "unas-secrets: ERROR: $*" >&2; exit 1; }

# Remove the download directory and the temporary mount of the pool, whatever the way the script ends.
cleanup() {
    [ -z "$WORK" ] || rm -rf -- "$WORK"
    [ -n "$TOP" ] || return 0
    if mountpoint -q "$TOP"; then
        umount "$TOP"
    fi
    rmdir "$TOP"
}

# Print the value of one setting, read without executing the settings file.
setting() { sed -n "s/^$1=//p" "$SETTINGS" | tail -n 1; }

# Tell whether the text is an IPv4 address.
is_ipv4() {
    local octet='(0|[1-9][0-9]{0,2})' part
    [[ "$1" =~ ^$octet\.$octet\.$octet\.$octet$ ]] || return 1
    for part in "${BASH_REMATCH[@]:1}"; do
        [ "$part" -le 255 ] || return 1
    done
}

# Tell whether the text is a DNS name, in lower case.
is_dns_name() {
    local label='[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?'
    [[ "$1" =~ ^$label(\.$label)*$ && "$1" =~ [a-z] && ${#1} -le 253 ]]
}

# Read the pool and the settings of the HTTPS listener. They end up in a unit, in the configuration of the vault
# and in a certificate: only strict values pass. Without SECRETS_HOSTS the vault listens on the loopback only.
check_settings() {
    local host hosts
    [ -r "$SETTINGS" ] || fail "missing $SETTINGS; copy settings.env.example to settings.env, fill it in, then run deploy.sh"
    POOL_UUID=$(setting POOL_UUID)
    [[ "$POOL_UUID" =~ ^[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}$ ]] \
        || fail "POOL_UUID in $SETTINGS is not a pool identifier; list them with: findmnt -rn -t btrfs -o TARGET | grep '^/volume/'"
    DRIVE_VOLUME=/volume/$POOL_UUID
    SECRETS_HOSTS=$(setting SECRETS_HOSTS)
    [ -n "$SECRETS_HOSTS" ] || return 0
    [[ "$SECRETS_HOSTS" =~ ^[^,]+(,[^,]+)*$ ]] \
        || fail "SECRETS_HOSTS in $SETTINGS is malformed; set it to the addresses and names the clients will use, separated by commas, for example SECRETS_HOSTS=192.168.1.106,unas.lan, or leave it empty"
    IFS=, read -r -a hosts <<<"$SECRETS_HOSTS"
    for host in "${hosts[@]}"; do
        if is_ipv4 "$host"; then
            SAN="$SAN,IP:$host"
        elif is_dns_name "$host"; then
            SAN="$SAN,DNS:$host"
        else
            fail "'$host' in SECRETS_HOSTS of $SETTINGS is neither an IPv4 address nor a DNS name in lower case"
        fi
    done
    SAN=${SAN#,}
    # The vault binds one address: a name would be resolved at each start, when the DNS may not answer yet.
    is_ipv4 "${hosts[0]}" \
        || fail "the first value of SECRETS_HOSTS in $SETTINGS must be the IPv4 address of the NAS the vault listens on, for example SECRETS_HOSTS=192.168.1.106,unas.lan"
    LISTEN_ADDRESS=${hosts[0]}
    SECRETS_PORT=$(setting SECRETS_PORT)
    # The vault does not run as root: it cannot open a port below 1024.
    [[ "$SECRETS_PORT" =~ ^[1-9][0-9]{3,4}$ ]] && [ "$SECRETS_PORT" -ge 1024 ] && [ "$SECRETS_PORT" -le 65535 ] \
        || fail "SECRETS_PORT in $SETTINGS must be a port between 1024 and 65535, for example SECRETS_PORT=8200"
}

# Stop when another program already listens on the port. Our own service, on a later run, is not in the way.
check_port_free() {
    local port=$1 unit=$2 listener main_pid
    listener=$(ss -Hltnp "sport = :$port") || fail "cannot list the listening ports; check: ss -ltnp"
    [ -n "$listener" ] || return 0
    main_pid=$(systemctl show -p MainPID --value "$unit")
    [[ "$main_pid" != 0 && "$listener" == *"pid=$main_pid,"* ]] \
        || fail "port $port is already used by another program (see: ss -ltnp); stop it, then run again"
}

# Tell whether the binary of the pinned OpenBao release is already in place.
bao_installed() { [ -x "$BAO" ] && [[ "$("$BAO" version 2>/dev/null)" == "OpenBao v$BAO_VERSION "* ]]; }

# Find the device of the storage pool, through the volume Drive has mounted.
check_storage() {
    # The pool device is mounted a second time below, which is only safe once Drive has its volume:
    # Ubiquiti's storage daemon mounts it only if the device is mounted nowhere.
    mountpoint -q "$DRIVE_VOLUME" || fail "Drive volume $DRIVE_VOLUME is not mounted; check POOL_UUID, or fix the NAS storage first"
    [ "$(findmnt -no FSTYPE "$DRIVE_VOLUME")" = btrfs ] || fail "$DRIVE_VOLUME is not btrfs; only btrfs pools are supported"
    # The mount unit finds the pool by its file system identifier, which Drive also uses as the volume name.
    [ "$(findmnt -no UUID "$DRIVE_VOLUME")" = "$POOL_UUID" ] \
        || fail "the file system mounted on $DRIVE_VOLUME does not carry the identifier $POOL_UUID; this storage layout is not supported"
    DEVICE=$(findmnt -nvo SOURCE "$DRIVE_VOLUME")
    [ -b "$DEVICE" ] || fail "cannot find the block device of $DRIVE_VOLUME (got '$DEVICE')"
}

# Check what the installation needs on this NAS: the tools, the deployed files, the kit, the pool, room and free ports.
check_system() {
    local tool name free
    for tool in curl tar sha256sum openssl python3 useradd ss systemctl btrfs findmnt mountpoint; do
        command -v "$tool" >/dev/null || fail "$tool not found; this NAS is not supported"
    done
    [ "$(uname -m)" = aarch64 ] || fail "this script installs the arm64 build of OpenBao; this machine is $(uname -m)"
    for name in "units/$MOUNT_UNIT" "units/$VAULT_UNIT" "units/$API_UNIT" "units/$RESTORE_PATH_UNIT" "units/$RESTORE_UNIT" \
        secrets-restore.sh ui/unas-secretsd; do
        [ -r "$BASE/$name" ] || fail "missing $BASE/$name; build unas-secretsd and copy the files again with deploy.sh (see features/secrets/README.md)"
    done
    # The nginx rule of the Secrets API is put in place by the unit of the kit, at each start of nginx.
    [ -e "$UNITDIR/$NGINX_UNIT" ] || fail "the kit is not installed; run: bash $BASE/install.sh, then run again"
    check_storage
    if ! bao_installed; then
        free=$(df --output=avail -m /persistent | tail -n 1 | tr -d ' ') || fail "cannot read the free space of /persistent"
        [ "$free" -ge "$DOWNLOAD_SPACE" ] || fail "/persistent has $free MB free; the download of OpenBao needs $DOWNLOAD_SPACE MB"
    fi
    check_port_free "$VAULT_PORT" "$VAULT_UNIT"
    check_port_free "$CLUSTER_PORT" "$VAULT_UNIT"
    check_port_free "$API_PORT" "$API_UNIT"
    [ -z "$LISTEN_ADDRESS" ] || check_port_free "$SECRETS_PORT" "$VAULT_UNIT"
}

# Tell whether the certificate was made for this address or name of SECRETS_HOSTS.
certificate_covers() {
    local option=-checkhost match
    if is_ipv4 "$1"; then
        option=-checkip
    fi
    match=$(openssl x509 -in "$CERT" -noout "$option" "$1" 2>/dev/null) || true
    [[ "$match" == *"does match certificate"* ]]
}

# Check the certificate an earlier run left. It is never replaced silently: every client holds a copy of it.
check_certificate() {
    local host
    if [ -n "$LISTEN_ADDRESS" ] && { [ -e "$CERT" ] || [ -e "$KEY" ]; }; then
        [ -e "$CERT" ] && [ -e "$KEY" ] \
            || fail "only one of $CERT and $KEY exists; remove it and run again: a new certificate is then created, to copy to every client"
        openssl x509 -in "$CERT" -noout -checkend 0 >/dev/null 2>&1 \
            || fail "$CERT is expired or unreadable; remove it and $KEY, then run again and copy the new certificate to every client"
        for host in ${SECRETS_HOSTS//,/ }; do
            certificate_covers "$host" \
                || fail "$CERT was not made for '$host' of SECRETS_HOSTS; remove it and $KEY, then run again and copy the new certificate to every client"
        done
    fi
}

# Create a system user without a home nor a shell, unless it exists.
ensure_user() {
    id -u "$1" >/dev/null 2>&1 && return 0
    useradd --system --user-group --no-create-home --home-dir /nonexistent --shell /usr/sbin/nologin "$1" \
        || fail "cannot create the user $1; check: useradd --system $1"
    log "user $1 created"
}

# Download the pinned OpenBao release, check it, and put its binary in place.
install_bao() {
    bao_installed && return 0
    WORK=$(mktemp -d "$SECRETS/download.XXXXXX")
    log "downloading OpenBao $BAO_VERSION"
    curl -fsSL --max-time "$DOWNLOAD_TIMEOUT" -o "$WORK/bao.tar.gz" "$BAO_URL" \
        || fail "cannot download $BAO_URL; check the Internet access of the NAS, then run again"
    echo "$BAO_SHA256  $WORK/bao.tar.gz" | sha256sum --status -c - \
        || fail "the archive downloaded from $BAO_URL does not have the expected SHA-256; nothing of it was installed"
    tar -xzf "$WORK/bao.tar.gz" -C "$WORK" bao || fail "the archive of OpenBao holds no file named bao"
    # Renamed into place: it also works while the vault runs the old binary.
    install -m 0755 "$WORK/bao" "$BAO.new"
    mv -f "$BAO.new" "$BAO"
    log "OpenBao $BAO_VERSION installed: $BAO"
}

# Create the certificate the clients will trust, made for the names of SECRETS_HOSTS, and its private key.
create_certificate() {
    # The empty configuration keeps the system defaults of openssl out of the certificate.
    openssl req -x509 -config /dev/null -newkey ec -pkeyopt ec_paramgen_curve:prime256v1 -noenc -days "$CERT_DAYS" \
        -subj "/CN=unas-secrets" -addext "subjectAltName=$SAN" -addext "basicConstraints=critical,CA:FALSE" \
        -addext "keyUsage=critical,digitalSignature" -addext "extendedKeyUsage=serverAuth" \
        -keyout "$KEY" -out "$CERT" 2>/dev/null \
        || fail "openssl could not create the certificate; remove $CERT and $KEY if they exist, then run again"
    log "certificate created for $SECRETS_HOSTS, valid $CERT_DAYS days: $CERT"
}

# Write the configuration of the vault: its data, the loopback listener, the key that opens it, and the
# HTTPS listener when SECRETS_HOSTS asks for one.
write_config() {
    {
        cat <<CONFIG
ui = false
api_addr = "http://127.0.0.1:$VAULT_PORT"
cluster_addr = "http://127.0.0.1:$CLUSTER_PORT"
storage "raft" {
  path = "$DATA"
  node_id = "unas"
}
# The Secrets API of Drive, on the loopback.
listener "tcp" {
  address = "127.0.0.1:$VAULT_PORT"
  tls_disable = true
}
# The vault opens by itself at each start, with this key.
seal "static" {
  current_key_id = "unas-1"
  current_key = "file://$SEAL_KEY"
}
CONFIG
        [ -z "$LISTEN_ADDRESS" ] || cat <<CONFIG
# The clients of the network, over HTTPS only.
listener "tcp" {
  address = "$LISTEN_ADDRESS:$SECRETS_PORT"
  tls_cert_file = "$CERT"
  tls_key_file = "$KEY"
  tls_min_version = "tls12"
}
CONFIG
    } | install -m 0644 /dev/stdin "$CONFIG"
}

# Create the users and put the two programs in place.
install_programs() {
    install -d -m 0755 "$SECRETS" "$BIN"
    ensure_user "$VAULT_USER"
    ensure_user "$API_USER"
    install_bao
    install -m 0755 "$BASE/ui/unas-secretsd" "$SECRETSD.new"
    mv -f "$SECRETSD.new" "$SECRETSD"
}

# Create the subvolume of the data in the pool, unless it exists. Copy-on-write stays on: btrfs then checks
# and repairs the data of the vault like those of Drive.
create_subvolume() {
    TOP=$(mktemp -d /run/unas-secrets-top.XXXXXX)
    mount -o subvolid=5 "$DEVICE" "$TOP"
    if [ ! -d "$TOP/$SUBVOLUME" ]; then
        btrfs subvolume create "$TOP/$SUBVOLUME" >/dev/null
        log "subvolume $SUBVOLUME created in the pool"
    fi
    umount "$TOP"
    rmdir "$TOP"
    TOP=
}

# Mount the data of the vault through their unit, written from its template for the pool of this NAS.
mount_storage() {
    mountpoint -q "$STORE" || create_subvolume
    sed "s/@POOL_UUID@/$POOL_UUID/g" "$BASE/units/$MOUNT_UNIT" | install -m 0644 /dev/stdin "$UNITDIR/$MOUNT_UNIT"
    systemctl daemon-reload
    if ! mountpoint -q "$STORE"; then
        systemctl start "$MOUNT_UNIT" || fail "cannot mount the subvolume $SUBVOLUME on $STORE; check: systemctl status $MOUNT_UNIT"
    fi
    mountpoint -q "$STORE" || fail "$STORE is not mounted; check: systemctl status $MOUNT_UNIT"
    install -d -m 0700 "$DATA"
}

# Tell the rest of the script to wait for a backup when the pool holds a vault whose key is not here.
# A new key must never be drawn then: it would not open the data.
check_key() {
    [ -n "$(ls -A "$DATA")" ] || return 0
    [ -s "$SEAL_KEY" ] || WAITING=yes
}

# Give a file of the vault, when it exists, its owner, its group and its mode. A symbolic link is refused:
# root must never change the owner or the mode of the file a link points to.
give() {
    local path=$1 owner=$2 mode=$3
    if [ -L "$path" ]; then
        fail "$path is a symbolic link; the files of the vault are regular files: move it away, then run again"
    fi
    [ -e "$path" ] || return 0
    chown -h "$owner" "$path"
    chmod "$mode" "$path"
}

# Create the key of the vault, its certificate and its configuration. What exists is kept.
install_vault_files() {
    # Every file created below is reserved to its owner.
    umask 077
    # The directory stays to root: the users that read its files can then neither replace one nor add one.
    [ ! -L "$VAULT" ] || fail "$VAULT is a symbolic link; it must be a directory: move it away, then run again"
    install -d -m 0755 -o root -g root "$VAULT"
    if [ "$WAITING" = no ] && [ ! -e "$SEAL_KEY" ]; then
        openssl rand -out "$SEAL_KEY" 32 || fail "openssl could not draw the key of the vault"
        log "key of the vault created: $SEAL_KEY"
    fi
    if [ -n "$LISTEN_ADDRESS" ] && [ ! -e "$CERT" ]; then
        create_certificate
    fi
    write_config
    # A firmware update may give the user another number: the files follow the name.
    chown -hR "$VAULT_USER:$VAULT_USER" "$DATA"
    # The vault reads its key; the Secrets API reads it too, and nothing else of the vault, to give it in a backup.
    give "$SEAL_KEY" "$VAULT_USER:$API_USER" 0440
    give "$CERT" root:root 0644
    give "$KEY" "$VAULT_USER:$VAULT_USER" 0400
    install -d -m 0700 -o "$API_USER" -g "$API_USER" "$RESTORE"
}

# Copy the units to systemd, make them start at boot, and start the watch of the restore directory.
install_units() {
    install -m 0644 "$BASE/units/$VAULT_UNIT" "$BASE/units/$API_UNIT" "$BASE/units/$RESTORE_PATH_UNIT" "$BASE/units/$RESTORE_UNIT" "$UNITDIR/"
    remove_units_left secrets "$MOUNT_UNIT" "$VAULT_UNIT" "$API_UNIT" "$RESTORE_PATH_UNIT" "$RESTORE_UNIT"
    systemctl daemon-reload
    record_units secrets "$MOUNT_UNIT" "$VAULT_UNIT" "$API_UNIT" "$RESTORE_PATH_UNIT" "$RESTORE_UNIT"
    systemctl enable "$VAULT_UNIT" "$API_UNIT" "$RESTORE_PATH_UNIT"
    systemctl start "$RESTORE_PATH_UNIT" || fail "cannot watch $RESTORE for an uploaded backup; check: systemctl status $RESTORE_PATH_UNIT"
}

# Wait until the address answers over HTTP, whatever the answer. On a timeout the log of the unit is named.
wait_for() {
    local address=$1 unit=$2 tries=0
    until curl -sS -o /dev/null --max-time 5 "$address" 2>/dev/null; do
        tries=$((tries + 1))
        [ "$tries" -lt "$START_TIMEOUT" ] \
            || fail "$unit does not answer after $START_TIMEOUT s; read its log with: journalctl -u $unit -n 30"
        sleep 1
    done
}

# Wait until the vault is open and takes requests. It opens by itself once initialized, then needs a moment
# to become the active node: its health address answers 200 only then.
wait_until_open() {
    local tries=0
    until curl -sf -o /dev/null --max-time 5 "$BAO_ADDR/v1/sys/health"; do
        tries=$((tries + 1))
        [ "$tries" -lt "$START_TIMEOUT" ] \
            || fail "the vault is not open and active after $START_TIMEOUT s; read its log with: journalctl -u $VAULT_UNIT -n 30"
        sleep 1
    done
}

# Create the vault in the empty data directory. The recovery key and the root token go to INIT, and nowhere else.
initialize_vault() {
    local status=0
    "$BAO" operator init -status >/dev/null 2>&1 || status=$?
    case $status in
        0) return 0 ;;
        2) ;;
        *) fail "cannot ask the vault whether it is initialized; read its log with: journalctl -u $VAULT_UNIT -n 30" ;;
    esac
    [ ! -e "$INIT" ] || fail "$INIT exists and the vault is empty; it belongs to an earlier vault: move it away, then run again"
    "$BAO" operator init -recovery-shares=1 -recovery-threshold=1 -format=json > "$INIT.new" \
        || fail "the vault refused its initialization; read its log with: journalctl -u $VAULT_UNIT -n 30"
    mv "$INIT.new" "$INIT"
    log "vault created; its recovery key and its root token are in $INIT"
}

# Run one bao command with the root token, given through the environment and never on a command line.
as_root() { BAO_TOKEN=$ROOT_TOKEN "$BAO" "$@"; }

# Give the vault what the Secrets API needs: the KV mount, a policy limited to it, and a token of that policy.
# It needs the root token of INIT, and runs only while the token of the API is missing.
configure_vault() {
    local ROOT_TOKEN mounts
    [ -r "$INIT" ] || fail "$TOKEN is missing and so is $INIT; put $INIT back from your copy, then run again: it holds the root token that creates the token of the Secrets API"
    ROOT_TOKEN=$(python3 -I -c 'import json, sys
print(json.load(open(sys.argv[1], encoding="utf-8"))["root_token"])' "$INIT") \
        || fail "$INIT holds no root token; put it back from your copy, then run again"
    mounts=$(as_root secrets list -format=json) || fail "the vault refused the root token of $INIT"
    if [[ "$mounts" != *"\"$MOUNT/\""* ]]; then
        as_root secrets enable -path="$MOUNT" -version=2 kv >/dev/null || fail "cannot create the mount $MOUNT of the vault"
    fi
    as_root policy write "$POLICY" - >/dev/null <<RULES || fail "cannot write the policy $POLICY of the vault"
path "$MOUNT/data/*" { capabilities = ["create", "read", "update"] }
path "$MOUNT/metadata/*" { capabilities = ["read", "list", "delete"] }
RULES
    as_root auth tune -max-lease-ttl="$TOKEN_PERIOD" token/ >/dev/null || fail "cannot raise the lifetime of the tokens of the vault"
    as_root token create -orphan -no-default-policy -policy="$POLICY" -period="$TOKEN_PERIOD" \
        -display-name=unas-secretsd -field=token > "$TOKEN.new" \
        || fail "cannot create the token of the Secrets API"
    [ -s "$TOKEN.new" ] || fail "the vault gave an empty token for the Secrets API"
    mv "$TOKEN.new" "$TOKEN"
    log "mount $MOUNT, policy $POLICY and token of the Secrets API created"
}

# Put the nginx rule of the Secrets API in place, through the unit of the kit, and check that nginx took it.
apply_nginx_rule() {
    systemctl restart "$NGINX_UNIT" \
        || fail "nginx runs without some rules of the kit; see $NGINX_STATE and: journalctl -u $NGINX_UNIT"
    grep -qx "secrets active" "$NGINX_STATE" \
        || fail "nginx did not take the rule of the Secrets API; see $NGINX_STATE and: journalctl -u $NGINX_UNIT"
}

# Start the Secrets API and put its nginx rule in place.
start_api() {
    systemctl restart "$API_UNIT"
    wait_for "http://127.0.0.1:$API_PORT/" "$API_UNIT"
    apply_nginx_rule
}

# Leave the vault stopped and start the Secrets API alone: its page asks for the backup, and the restore
# units put the key back and start the vault.
wait_for_backup() {
    systemctl stop "$VAULT_UNIT"
    start_api
    log "the subvolume $SUBVOLUME holds a vault and its key $SEAL_KEY is missing: no key was created and the vault is stopped"
    log "reload Drive, open its Secrets page and upload the backup file of this vault; or put the key back from your copy (owner $VAULT_USER, group $API_USER, mode 440), then run again"
}

# Check everything, then create what is missing, start the vault, prepare it and start the Secrets API.
main() {
    [ $# -eq 0 ] || fail "usage: secrets-install.sh (no argument)"
    [ "$(id -u)" -eq 0 ] || fail "must run as root"
    [ -r "$BASE/kit-installed.sh" ] || fail "missing $BASE/kit-installed.sh; copy the files again with deploy.sh"
    # shellcheck source=platform/nas/kit-installed.sh
    . "$BASE/kit-installed.sh"
    units_recorded secrets > /dev/null
    check_settings
    check_system
    check_certificate
    trap cleanup EXIT

    install_programs
    mount_storage
    check_key
    install_vault_files
    install_units
    if [ "$WAITING" = yes ]; then
        wait_for_backup
        return 0
    fi
    systemctl restart "$VAULT_UNIT"
    wait_for "$BAO_ADDR/v1/sys/seal-status" "$VAULT_UNIT"
    initialize_vault
    wait_until_open
    [ -e "$TOKEN" ] || configure_vault
    # A firmware update may give the user another number: the file follows the name.
    give "$TOKEN" "$API_USER:$API_USER" 0600
    start_api
    log "vault and Secrets API started; reload Drive and open its Secrets page"
    [ ! -e "$INIT" ] || log "move $INIT to a safe place off the NAS: it holds the recovery key and the root token of the vault"
    log "download the backup from the Secrets page (Vault, Download Backup) and keep it off the NAS: without the key it holds, the data of the vault cannot be opened"
    [ -z "$LISTEN_ADDRESS" ] || log "the clients reach the vault at https://$LISTEN_ADDRESS:$SECRETS_PORT with the certificate $CERT"
}

main "$@"
