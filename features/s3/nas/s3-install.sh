#!/bin/bash
# Install and start the optional S3 server of the NAS: one systemd unit that serves a UniFi Drive shared drive
# over S3 and HTTPS, with the rclone Ubiquiti ships. The buckets are the folders of the folder "buckets", at the
# root of the shared drive: nothing else of the shared drive is served.
# Usage: bash /persistent/unas-kit/s3-install.sh
# Requires the files copied by deploy.sh, the S3 settings of settings.env, and the shared drive created in Drive.
# The first run creates the folder of the buckets, the certificate and one key pair. A later run keeps them, and
# restarts the server.
# Nothing is changed before every check has passed. Safe to run again, for example after a firmware update.
set -euo pipefail

BASE=/persistent/unas-kit
SETTINGS=$BASE/settings.env
UNITDIR=/etc/systemd/system
UNIT=unas-s3.service
S3DIR=$BASE/s3
CERT=$S3DIR/tls.crt
KEY=$S3DIR/tls.key
AUTH=$S3DIR/auth.env
RCLONE=/usr/sbin/rclone
# The user UniFi Drive runs as: the objects must stay readable and writable by Drive and by SMB.
SERVICE_USER=unifi-drive
# Folder at the root of the shared drive that holds the buckets.
BUCKETS_FOLDER=buckets
CERT_DAYS=3650
# Seconds given to the server to answer after its start.
START_TIMEOUT=20
POOL_UUID=
S3_SHARE=
S3_PORT=
S3_HOSTS=
DRIVE_VOLUME=
DATA=
BUCKETS=
SAN=
FIRST_HOST=

# Print an informational line.
log() { echo "unas-s3: $*"; }

# Print an error with its remediation and stop.
fail() { echo "unas-s3: ERROR: $*" >&2; exit 1; }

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

# Read S3_HOSTS and build the list of names the certificate must cover, in the form openssl expects.
check_hosts() {
    local host hosts
    S3_HOSTS=$(setting S3_HOSTS)
    [[ "$S3_HOSTS" =~ ^[^,]+(,[^,]+)*$ ]] \
        || fail "S3_HOSTS in $SETTINGS is empty or malformed; set it to the addresses and names the clients will use, separated by commas, for example S3_HOSTS=192.168.1.106,unas.lan"
    IFS=, read -r -a hosts <<<"$S3_HOSTS"
    for host in "${hosts[@]}"; do
        if is_ipv4 "$host"; then
            SAN="$SAN,IP:$host"
        elif is_dns_name "$host"; then
            SAN="$SAN,DNS:$host"
        else
            fail "'$host' in S3_HOSTS of $SETTINGS is neither an IPv4 address nor a DNS name in lower case"
        fi
    done
    SAN=${SAN#,}
    FIRST_HOST=${hosts[0]}
}

# Read and validate the settings. They end up in a unit file and in a certificate: only strict values pass.
check_settings() {
    [ -r "$SETTINGS" ] || fail "missing $SETTINGS; copy settings.env.example to settings.env, fill it in, then run deploy.sh"
    POOL_UUID=$(setting POOL_UUID)
    [[ "$POOL_UUID" =~ ^[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}$ ]] \
        || fail "POOL_UUID in $SETTINGS is not a pool identifier; list them with: findmnt -rn -t btrfs -o TARGET | grep '^/volume/'"
    S3_SHARE=$(setting S3_SHARE)
    [[ "$S3_SHARE" =~ ^[A-Za-z0-9][A-Za-z0-9._-]{0,62}$ ]] \
        || fail "S3_SHARE in $SETTINGS must be the name of a shared drive made of letters, digits, dots, dashes and underscores; create such a shared drive in UniFi Drive and set S3_SHARE to its name"
    S3_PORT=$(setting S3_PORT)
    # The server does not run as root: it cannot open a port below 1024.
    [[ "$S3_PORT" =~ ^[1-9][0-9]{3,4}$ ]] && [ "$S3_PORT" -ge 1024 ] && [ "$S3_PORT" -le 65535 ] \
        || fail "S3_PORT in $SETTINGS must be a port between 1024 and 65535, for example S3_PORT=9000"
    check_hosts
    DRIVE_VOLUME=/volume/$POOL_UUID
    DATA=$DRIVE_VOLUME/.srv/.unifi-drive/$S3_SHARE/.data
    BUCKETS=$DATA/$BUCKETS_FOLDER
}

# Stop when another program already listens on the S3 port. Our own server, on a later run, is not in the way.
check_port_free() {
    local listener main_pid
    listener=$(ss -Hltnp "sport = :$S3_PORT") || fail "cannot list the listening ports; check: ss -ltnp"
    [ -n "$listener" ] || return 0
    main_pid=$(systemctl show -p MainPID --value "$UNIT")
    [[ "$main_pid" != 0 && "$listener" == *"pid=$main_pid,"* ]] \
        || fail "port $S3_PORT is already used by another program (see: ss -ltnp); choose another S3_PORT in $SETTINGS"
}

# Check the folder of the buckets when it already exists: a real folder, that the Drive user can write to.
# A missing folder is created later, once every check has passed.
check_buckets_folder() {
    [ -e "$BUCKETS" ] || [ -L "$BUCKETS" ] || return 0
    [ -d "$BUCKETS" ] && [ ! -L "$BUCKETS" ] \
        || fail "$BUCKETS exists and is not a folder; the S3 server keeps its buckets in the folder '$BUCKETS_FOLDER' of the shared drive: rename that file in UniFi Drive"
    runuser -u "$SERVICE_USER" -- test -w "$BUCKETS" || fail "the user $SERVICE_USER cannot write to $BUCKETS; this layout is not supported"
}

# Check what the server needs on this NAS: rclone, the Drive user, the Drive volume and the shared drive.
check_system() {
    local help
    [ -x "$RCLONE" ] || fail "$RCLONE not found; it comes with UniFi Drive (package unifi-rclone)"
    help=$("$RCLONE" serve s3 --help 2>&1) || fail "$RCLONE cannot serve S3; rclone 1.65 or later is needed, check: $RCLONE version"
    [[ "$help" == *--auth-key* && "$help" == *--etag-hash* ]] \
        || fail "$RCLONE does not know the S3 options this integration uses; it was written for rclone 1.74, check: $RCLONE version"
    command -v openssl >/dev/null || fail "openssl not found; it is needed to create and check the certificate"
    command -v curl >/dev/null || fail "curl not found; it is needed to check that the server answers"
    id -u "$SERVICE_USER" >/dev/null 2>&1 || fail "no user $SERVICE_USER on this NAS; is UniFi Drive installed?"
    [ -r "$BASE/units/$UNIT" ] || fail "missing $BASE/units/$UNIT; copy the files again with deploy.sh"
    # The unit refuses to start without the Drive volume: check it here, where the error can be explained.
    mountpoint -q "$DRIVE_VOLUME" || fail "Drive volume $DRIVE_VOLUME is not mounted; check POOL_UUID, or fix the NAS storage first"
    [ -d "$DATA" ] || fail "no shared drive named '$S3_SHARE' in the pool ($DATA not found); create it in UniFi Drive, or fix S3_SHARE in $SETTINGS"
    runuser -u "$SERVICE_USER" -- test -w "$DATA" || fail "the user $SERVICE_USER cannot write to $DATA; this layout is not supported"
    check_buckets_folder
    check_port_free
}

# Tell whether the certificate was made for this address or name of S3_HOSTS.
certificate_covers() {
    local option=-checkhost match
    if is_ipv4 "$1"; then
        option=-checkip
    fi
    match=$(openssl x509 -in "$CERT" -noout "$option" "$1" 2>/dev/null) || true
    [[ "$match" == *"does match certificate"* ]]
}

# Tell whether the key pair file holds exactly one well-formed line. Its content is never printed.
key_pairs_well_formed() {
    local pair='"[A-Za-z0-9]{3,128},[A-Za-z0-9]{16,128}"'
    [ "$(wc -l <"$AUTH")" -eq 1 ] && grep -qxE "RCLONE_AUTH_KEY='$pair(,$pair)*'" "$AUTH"
}

# Check the certificate, the private key and the key pairs left by an earlier run. They are never replaced
# silently: every client holds a copy of the certificate and of one key pair.
check_credentials() {
    local host
    if [ -e "$CERT" ] || [ -e "$KEY" ]; then
        [ -e "$CERT" ] && [ -e "$KEY" ] \
            || fail "only one of $CERT and $KEY exists; remove it and run again: a new certificate is then created, to copy to every client"
        openssl x509 -in "$CERT" -noout -checkend 0 >/dev/null 2>&1 \
            || fail "$CERT is expired or unreadable; remove it and $KEY, then run again and copy the new certificate to every client"
        for host in ${S3_HOSTS//,/ }; do
            certificate_covers "$host" \
                || fail "$CERT was not made for '$host' of S3_HOSTS; remove it and $KEY, then run again and copy the new certificate to every client"
        done
    fi
    if [ -e "$AUTH" ] && ! key_pairs_well_formed; then
        fail "$AUTH is malformed; it must hold one line of the form RCLONE_AUTH_KEY='\"<id>,<secret>\",\"<id>,<secret>\"', each id of 3 letters or digits or more and each secret of 16 or more; fix it, or remove it so that a new key pair is created"
    fi
}

# Create the certificate the clients will trust, made for the names of S3_HOSTS, and its private key.
create_certificate() {
    # The empty configuration keeps the system defaults of openssl out of the certificate.
    openssl req -x509 -config /dev/null -newkey ec -pkeyopt ec_paramgen_curve:prime256v1 -noenc -days "$CERT_DAYS" \
        -subj "/CN=unas-s3" -addext "subjectAltName=$SAN" -addext "basicConstraints=critical,CA:FALSE" \
        -addext "keyUsage=critical,digitalSignature" -addext "extendedKeyUsage=serverAuth" \
        -keyout "$KEY" -out "$CERT" 2>/dev/null \
        || fail "openssl could not create the certificate; remove $CERT and $KEY if they exist, then run again"
    log "certificate created for $S3_HOSTS, valid $CERT_DAYS days: $CERT"
}

# Create the first key pair. rclone reads RCLONE_AUTH_KEY as a CSV list of "id,secret" pairs, each in double
# quotes; the single quotes keep systemd from removing them when it reads the file.
create_key_pair() {
    local id secret
    id=$(openssl rand -hex 10) || fail "openssl could not draw a random key identifier"
    secret=$(openssl rand -hex 20) || fail "openssl could not draw a random secret"
    printf "RCLONE_AUTH_KEY='\"%s,%s\"'\n" "${id^^}" "$secret" >"$AUTH"
    log "key pair created, readable by root only: $AUTH"
}

# Create the folder of the buckets as the Drive user, with the mode Drive and SMB give to a folder.
create_buckets_folder() {
    runuser -u "$SERVICE_USER" -- mkdir -m 0770 "$BUCKETS" \
        || fail "the user $SERVICE_USER could not create $BUCKETS; create the folder '$BUCKETS_FOLDER' at the root of the shared drive '$S3_SHARE' in UniFi Drive, then run this script again"
    log "folder of the buckets created: $BUCKETS"
}

# Write the unit from its template, with the settings of this NAS.
install_unit() {
    sed -e "s/@POOL_UUID@/$POOL_UUID/g" -e "s/@S3_SHARE@/$S3_SHARE/g" -e "s/@S3_PORT@/$S3_PORT/g" \
        -e "s/@S3_FOLDER@/$BUCKETS_FOLDER/g" "$BASE/units/$UNIT" \
        | install -m 0644 /dev/stdin "$UNITDIR/$UNIT"
}

# Wait until the server answers over HTTPS with a certificate valid for the first name of S3_HOSTS.
# The connection goes to the loopback, so that it does not depend on the network nor on the DNS.
wait_for_server() {
    local tries=0
    until curl -sS -o /dev/null --max-time 5 --cacert "$CERT" --connect-to "::127.0.0.1:" "https://$FIRST_HOST:$S3_PORT/" 2>/dev/null; do
        tries=$((tries + 1))
        [ "$tries" -lt "$START_TIMEOUT" ] \
            || fail "the S3 server does not answer on port $S3_PORT after $START_TIMEOUT s; read its log with: journalctl -u $UNIT -n 30"
        sleep 1
    done
}

# Check everything, then create what is missing, install the unit and start the server.
main() {
    [ "$(id -u)" -eq 0 ] || fail "must run as root"
    [ -r "$BASE/kit-installed.sh" ] || fail "missing $BASE/kit-installed.sh; copy the files again with deploy.sh"
    # shellcheck source=platform/nas/kit-installed.sh
    . "$BASE/kit-installed.sh"
    units_recorded s3 > /dev/null
    check_settings
    check_system
    check_credentials

    [ -d "$BUCKETS" ] || create_buckets_folder
    # Every file created below is reserved to root.
    umask 077
    install -d -m 0700 "$S3DIR"
    [ -e "$CERT" ] || create_certificate
    [ -e "$AUTH" ] || create_key_pair
    install_unit
    remove_units_left s3 "$UNIT"
    systemctl daemon-reload
    record_units s3 "$UNIT"
    systemctl enable "$UNIT"
    systemctl restart "$UNIT"
    wait_for_server
    log "S3 server started on port $S3_PORT (HTTPS), buckets in the folder '$BUCKETS_FOLDER' of the shared drive '$S3_SHARE'"
    log "give the clients the certificate $CERT and one key pair of $AUTH"
}

main "$@"
