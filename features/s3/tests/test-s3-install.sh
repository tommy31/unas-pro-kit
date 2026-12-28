#!/bin/bash
# Test s3-install.sh against fake systemctl, rclone, curl, ss, mountpoint, id and runuser, and the real openssl.
# Each case runs a copy of the script pointed at its own temporary root: nothing is written outside it.
# Usage (the script under test requires root, so run it in a container):
#   docker run --rm -v "$PWD:/repo:ro" debian:trixie bash /repo/features/s3/tests/test-s3-install.sh
set -uo pipefail

NAS=$(cd "$(dirname "$0")/../nas" && pwd)
UUID=11111111-2222-3333-4444-555555555555
UNIT=unas-s3.service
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

# Write a fake command that records its arguments, then runs the given lines.
fake() {
    local name=$1
    shift
    { printf '#!/bin/sh\necho "%s $*" >> "%s"\n' "$name" "$CALLS"; printf '%s\n' "$@"; } > "$BIN/$name"
    chmod 755 "$BIN/$name"
}

# Start a case: a NAS root holding the deployed files and complete S3 settings, a mounted Drive volume with the
# shared drive "s3" writable by Drive, a free port, a server that answers once started, fake system commands,
# and a copy of s3-install.sh that only knows this root.
new_case() {
    ROOT=$(mktemp -d)
    BASE=$ROOT/persistent/unas-kit
    S3DIR=$BASE/s3
    UNITDIR=$ROOT/etc/systemd/system
    DATA=$ROOT/volume/$UUID/.srv/.unifi-drive/s3/.data
    BUCKETS=$DATA/buckets
    CALLS=$ROOT/calls
    STATE=$ROOT/state
    BIN=$ROOT/bin
    mkdir -p "$BASE/units" "$UNITDIR" "$DATA" "$STATE" "$BIN"
    cp "$NAS/units/$UNIT" "$BASE/units/"
    cp "$NAS/../../../platform/nas/kit-installed.sh" "$BASE/"
    write_settings s3 9000 192.168.1.106,unas.lan
    : > "$CALLS"
    touch "$STATE/mounted" "$STATE/drive-user" "$STATE/writable" "$STATE/server-up" "$STATE/listeners"
    echo 0 > "$STATE/uid"
    echo 0 > "$STATE/main-pid"
    echo "Flags: --auth-key stringArray --etag-hash string" > "$STATE/rclone-help"
    fake systemctl "if [ \"\$1\" = show ]; then cat '$STATE/main-pid'; fi"
    fake rclone "cat '$STATE/rclone-help'"
    fake curl "[ -e '$STATE/server-up' ]"
    fake ss "cat '$STATE/listeners'"
    fake mountpoint "[ -e '$STATE/mounted' ]"
    fake id "if [ \$# -eq 2 ]; then [ -e '$STATE/drive-user' ] && echo 988; else cat '$STATE/uid'; fi"
    # Runs the command as root when the Drive user may write: to the shared drive, and to the folder of the buckets.
    fake runuser "[ -e '$STATE/writable' ] || exit 1" \
        "case \"\$*\" in *'test -w '*/buckets) [ ! -e '$STATE/buckets-read-only' ] || exit 1 ;; esac" 'shift 3' '"$@"'
    fake sleep
    sed -e "s#/persistent/#$ROOT/persistent/#g" -e "s#/etc/#$ROOT/etc/#g" -e "s#=/volume/#=$ROOT/volume/#g" \
        -e "s#=/usr/sbin/rclone#=$BIN/rclone#" "$NAS/s3-install.sh" > "$ROOT/s3-install.sh"
}

# Write the settings of the case: shared drive, port and hosts of the S3 server.
write_settings() { printf 'POOL_UUID=%s\nS3_SHARE=%s\nS3_PORT=%s\nS3_HOSTS=%s\n' "$UUID" "$1" "$2" "$3" > "$BASE/settings.env"; }

# Run the copy under test from the root of the case, with the fake commands first in the PATH.
run_install() {
    (cd "$ROOT" && PATH="$BIN:$PATH" bash "$ROOT/s3-install.sh") > "$ROOT/output" 2>&1
    STATUS=$?
}

# Tell whether no command of the copy under test names a system path outside its root.
confined() { ! grep -qE "(^|[ =\"'])/(persistent|etc|mnt|volume|usr)(/|\$| )" < <(grep -v '^ *#' "$ROOT/s3-install.sh"); }

# Tell whether the script succeeded.
succeeded() { [ "$STATUS" -eq 0 ]; }

# Tell whether the script stopped with status 1 and an error naming the given text.
failed_with() { [ "$STATUS" -eq 1 ] && grep -q "ERROR: .*$1" "$ROOT/output"; }

# Tell whether this exact command line was run.
called() { grep -qxF -- "$1" "$CALLS"; }

# Tell whether the first command line was run before the second one.
before() {
    local first second
    first=$(grep -nxF -- "$1" "$CALLS" | head -n 1 | cut -d: -f1)
    second=$(grep -nxF -- "$2" "$CALLS" | head -n 1 | cut -d: -f1)
    [ -n "$first" ] && [ -n "$second" ] && [ "$first" -lt "$second" ]
}

# Tell whether nothing was created, installed nor started.
nothing_changed() {
    [ -z "$(ls -A "$UNITDIR")" ] && [ ! -e "$S3DIR" ] && ! grep -q ' mkdir ' "$CALLS" \
        && ! grep -qE '^systemctl (daemon-reload|enable|start|restart)' "$CALLS"
}

# Tell whether the path has the given octal mode.
has_mode() { [ "$(stat -c %a "$1" 2>/dev/null)" = "$2" ]; }

# Tell whether the certificate was made for this address or name.
covers() { [[ "$(openssl x509 -in "$S3DIR/tls.crt" -noout "$1" "$2" 2>/dev/null)" == *"does match certificate"* ]]; }

# Tell whether the certificate carries this text among its extensions.
has_extension() { [[ "$(openssl x509 -in "$S3DIR/tls.crt" -noout -ext basicConstraints,keyUsage,extendedKeyUsage 2>/dev/null)" == *"$1"* ]]; }

# Tell whether the certificate is still valid in this number of days.
valid_in_days() { openssl x509 -in "$S3DIR/tls.crt" -noout -checkend $(($1 * 86400)) > /dev/null; }

# Tell whether the private key is the one of the certificate.
key_matches_certificate() { [ "$(openssl x509 -in "$S3DIR/tls.crt" -noout -pubkey)" = "$(openssl pkey -in "$S3DIR/tls.key" -pubout)" ]; }

# Tell whether the key pair file is the single line rclone and systemd both read as one "id,secret" pair.
one_key_pair() { [ "$(wc -l < "$S3DIR/auth.env")" -eq 1 ] && grep -qxE "RCLONE_AUTH_KEY='\"[A-F0-9]{20},[a-f0-9]{40}\"'" "$S3DIR/auth.env"; }

# Tell whether the secret of the key pair appears nowhere in what the script printed.
secret_not_printed() {
    local secret
    secret=$(sed -n "s/.*,\([a-f0-9]*\)\"'\$/\1/p" "$S3DIR/auth.env")
    [ ${#secret} -eq 40 ] && ! grep -qF "$secret" "$ROOT/output"
}

# Make a certificate for the case by hand: its names, then any further option of openssl req.
make_certificate() {
    local names=$1
    shift
    mkdir -p "$S3DIR"
    openssl req -x509 -config /dev/null -newkey ec -pkeyopt ec_paramgen_curve:prime256v1 -noenc -subj "/CN=unas-s3" \
        -addext "subjectAltName=$names" -keyout "$S3DIR/tls.key" -out "$S3DIR/tls.crt" "$@" 2>/dev/null
}

[ "$(id -u)" -eq 0 ] || { echo "run as root, in a container (see the header)"; exit 2; }
[ -r "$NAS/s3-install.sh" ] || { echo "$NAS/s3-install.sh not found"; exit 2; }
export DEBIAN_FRONTEND=noninteractive
if ! command -v openssl > /dev/null; then
    { apt-get update -qq && apt-get install -y -qq --no-install-recommends openssl; } > /dev/null 2>&1 \
        || { echo "cannot install openssl"; exit 2; }
fi

echo "== first install"
new_case
check "copy under test writes nowhere outside its root" confined
run_install
check "exit status 0" succeeded
check "credentials directory reserved to root" has_mode "$S3DIR" 700
check "the unit installed is kept in the list of the S3 server" test "$(cat "$BASE/installed-units.s3")" = "$UNIT"
check "private key readable by root only" has_mode "$S3DIR/tls.key" 600
check "key pairs readable by root only" has_mode "$S3DIR/auth.env" 600
check "private key is the one of the certificate" key_matches_certificate
check "certificate made for the address of the settings" covers -checkip 192.168.1.106
check "certificate made for the name of the settings" covers -checkhost unas.lan
check "certificate not made for another address" test "$(covers -checkip 192.168.1.107; echo $?)" = 1
check "certificate is not a certification authority" has_extension "CA:FALSE"
check "certificate limited to server authentication" has_extension "TLS Web Server Authentication"
check "certificate still valid in nine years" valid_in_days $((9 * 365))
check "one key pair, in the form rclone and systemd read" one_key_pair
check "secret never printed" secret_not_printed
check "location of the key pairs printed" grep -q "$S3DIR/auth.env" "$ROOT/output"
check "unit installed, mode 644" has_mode "$UNITDIR/$UNIT" 644
check "no template marker left in the unit" test "$(grep -c '@[A-Z0-9_]*@' "$UNITDIR/$UNIT")" = 0
check "unit asserts the Drive volume of the settings" grep -qx "AssertPathIsMountPoint=/volume/$UUID" "$UNITDIR/$UNIT"
check "folder of the buckets created at the root of the shared drive, as the Drive user" called "runuser -u unifi-drive -- mkdir -m 0770 $BUCKETS"
check "folder of the buckets has the mode of a Drive folder" has_mode "$BUCKETS" 770
check "folder created before the server starts" before "runuser -u unifi-drive -- mkdir -m 0770 $BUCKETS" "systemctl restart $UNIT"
check "unit asserts the folder of the buckets, in the shared drive of the settings" grep -qx "AssertPathIsDirectory=/volume/$UUID/.srv/.unifi-drive/s3/.data/buckets" "$UNITDIR/$UNIT"
check "server may write to the folder of the buckets only" grep -qx "ReadWritePaths=/volume/$UUID/.srv/.unifi-drive/s3/.data/buckets" "$UNITDIR/$UNIT"
check "unit serves the folder of the buckets on the port of the settings" grep -qE "^ExecStart=.* --addr :9000 .* /volume/$UUID/.srv/.unifi-drive/s3/.data/buckets\$" "$UNITDIR/$UNIT"
check "no key pair in the unit" test "$(grep -c -- '--auth-key' "$UNITDIR/$UNIT")" = 0
check "systemd reloaded, then unit enabled, then restarted" before "systemctl daemon-reload" "systemctl enable $UNIT"
check "unit restarted" before "systemctl enable $UNIT" "systemctl restart $UNIT"
check "server probed on the loopback with the certificate and the first name" grep -qxF "curl -sS -o /dev/null --max-time 5 --cacert $S3DIR/tls.crt --connect-to ::127.0.0.1: https://192.168.1.106:9000/" "$CALLS"

echo "== second run on the same NAS, the server running on its port"
cp -p "$S3DIR/tls.crt" "$ROOT/tls.crt.first"
cp -p "$S3DIR/auth.env" "$ROOT/auth.env.first"
: > "$CALLS"
echo 4242 > "$STATE/main-pid"
echo 'LISTEN 0 4096 *:9000 *:* users:(("rclone",pid=4242,fd=7))' > "$STATE/listeners"
mkdir "$BUCKETS/backups"
run_install
check "exit status 0" succeeded
check "folder of the buckets kept with its bucket, not created again" test -d "$BUCKETS/backups" -a "$(grep -c ' mkdir ' "$CALLS")" = 0
check "certificate kept" cmp -s "$S3DIR/tls.crt" "$ROOT/tls.crt.first"
check "key pair kept" cmp -s "$S3DIR/auth.env" "$ROOT/auth.env.first"
check "unit restarted" called "systemctl restart $UNIT"

echo "== key pairs edited by hand: two pairs"
printf "RCLONE_AUTH_KEY='\"%s,%s\",\"%s,%s\"'\n" backup "$(openssl rand -hex 16)" k8s "$(openssl rand -hex 16)" > "$S3DIR/auth.env"
cp -p "$S3DIR/auth.env" "$ROOT/auth.env.two"
run_install
check "exit status 0" succeeded
check "both pairs kept" cmp -s "$S3DIR/auth.env" "$ROOT/auth.env.two"

echo "== key pairs edited by hand: quotes forgotten"
SECRET=$(openssl rand -hex 16)
printf 'RCLONE_AUTH_KEY=backup,%s\n' "$SECRET" > "$S3DIR/auth.env"
: > "$CALLS"
run_install
check "stops, gives the expected form" failed_with "auth.env is malformed"
check "content of the file not printed" test "$(grep -c "$SECRET" "$ROOT/output")" = 0
check "server not restarted" test "$(grep -c "systemctl restart" "$CALLS")" = 0

echo "== key pairs edited by hand: empty value, which would open the server to everyone"
printf "RCLONE_AUTH_KEY=''\n" > "$S3DIR/auth.env"
: > "$CALLS"
run_install
check "stops" failed_with "auth.env is malformed"
check "server not restarted" test "$(grep -c "systemctl restart" "$CALLS")" = 0

echo "== a name added to S3_HOSTS after the certificate was made"
new_case
make_certificate "IP:192.168.1.106"
run_install
check "stops, names the missing name" failed_with "was not made for 'unas.lan'"
check "nothing installed" test -z "$(ls -A "$UNITDIR")"

echo "== certificate expired"
new_case
make_certificate "IP:192.168.1.106,DNS:unas.lan" -not_before 20200101000000Z -not_after 20210101000000Z
run_install
check "stops, says how to renew it" failed_with "expired or unreadable"
check "nothing installed" test -z "$(ls -A "$UNITDIR")"

echo "== private key without its certificate"
new_case
make_certificate "IP:192.168.1.106,DNS:unas.lan"
mv "$S3DIR/tls.crt" "$ROOT/tls.crt.moved"
run_install
check "stops" failed_with "only one of"
check "nothing installed" test -z "$(ls -A "$UNITDIR")"

echo "== the server does not answer after its start"
new_case
mv "$STATE/server-up" "$STATE/server-down"
run_install
check "stops, names the log to read" failed_with "journalctl -u $UNIT"
check "gave the server twenty tries" test "$(grep -c '^curl ' "$CALLS")" = 20

echo "== port used by another program"
new_case
echo 'LISTEN 0 4096 *:9000 *:* users:(("minio",pid=777,fd=7))' > "$STATE/listeners"
run_install
check "stops, names the port" failed_with "port 9000 is already used"
check "nothing changed" nothing_changed

echo "== port used by another program while our server runs elsewhere"
new_case
echo 4242 > "$STATE/main-pid"
echo 'LISTEN 0 4096 *:9000 *:* users:(("minio",pid=777,fd=7))' > "$STATE/listeners"
run_install
check "stops, names the port" failed_with "port 9000 is already used"
check "nothing changed" nothing_changed

echo "== settings file missing"
new_case
mv "$BASE/settings.env" "$ROOT/settings.moved"
run_install
check "stops, names settings.env.example" failed_with "settings.env.example"
check "nothing changed" nothing_changed

echo "== POOL_UUID holding a shell command"
new_case
# shellcheck disable=SC2016 # the command substitution must reach the settings file unexpanded
printf 'POOL_UUID=$(touch injected)\nS3_SHARE=s3\nS3_PORT=9000\nS3_HOSTS=unas.lan\n' > "$BASE/settings.env"
run_install
check "stops" failed_with "not a pool identifier"
check "the command was not executed" test ! -e "$ROOT/injected"
check "nothing changed" nothing_changed

echo "== S3 settings left as in the example"
new_case
write_settings "" 9000 ""
run_install
check "stops, asks for the shared drive" failed_with "S3_SHARE"
check "nothing changed" nothing_changed

# shellcheck disable=SC2016 # the command substitution must reach the settings file unexpanded
for share in "../backups" "my share" "s3/sub" '$(touch injected)' "s3&x" ".hidden"; do
    echo "== S3_SHARE set to '$share'"
    new_case
    write_settings "$share" 9000 unas.lan
    run_install
    check "stops" failed_with "S3_SHARE"
    check "no command executed" test ! -e "$ROOT/injected"
    check "nothing changed" nothing_changed
done

for port in "" 80 1023 65536 090000 9000x "9000; touch injected"; do
    echo "== S3_PORT set to '$port'"
    new_case
    write_settings s3 "$port" unas.lan
    run_install
    check "stops" failed_with "S3_PORT"
    check "no command executed" test ! -e "$ROOT/injected"
    check "nothing changed" nothing_changed
done

# shellcheck disable=SC2016 # the command substitution must reach the settings file unexpanded
for hosts in "" "192.168.1.300" "192.168.1" "010.0.0.1" "Unas.lan" "unas.lan," "unas.lan,,nas" "unas_1.lan" "unas.lan nas" "-nas.lan" "12.34" 'x$(touch injected)' "nas.lan,DNS:evil.example"; do
    echo "== S3_HOSTS set to '$hosts'"
    new_case
    write_settings s3 9000 "$hosts"
    run_install
    check "stops" failed_with "S3_HOSTS"
    check "no command executed" test ! -e "$ROOT/injected"
    check "nothing changed" nothing_changed
done

echo "== one name only, the highest port"
new_case
write_settings Backups-2026_s3.v1 65535 nas
mkdir -p "$ROOT/volume/$UUID/.srv/.unifi-drive/Backups-2026_s3.v1/.data"
run_install
check "exit status 0" succeeded
check "certificate made for the name" covers -checkhost nas
check "unit listens on the port" grep -qE "^ExecStart=.* --addr :65535 " "$UNITDIR/$UNIT"
check "unit serves the folder of the buckets of the shared drive" grep -qx "AssertPathIsDirectory=/volume/$UUID/.srv/.unifi-drive/Backups-2026_s3.v1/.data/buckets" "$UNITDIR/$UNIT"
check "folder of the buckets created in that shared drive" test -d "$ROOT/volume/$UUID/.srv/.unifi-drive/Backups-2026_s3.v1/.data/buckets"

echo "== rclone missing"
new_case
mv "$BIN/rclone" "$ROOT/rclone.moved"
run_install
check "stops, names the package" failed_with "unifi-rclone"
check "nothing changed" nothing_changed

echo "== rclone too old to serve S3"
new_case
fake rclone "echo 'Error: unknown command \"s3\" for \"rclone serve\"' >&2" "exit 1"
run_install
check "stops, names the version needed" failed_with "rclone 1.65 or later"
check "nothing changed" nothing_changed

echo "== rclone without the options of the unit"
new_case
echo "Flags: --auth-key stringArray" > "$STATE/rclone-help"
run_install
check "stops" failed_with "does not know the S3 options"
check "nothing changed" nothing_changed

echo "== no Drive user"
new_case
mv "$STATE/drive-user" "$STATE/no-drive-user"
run_install
check "stops, names the user" failed_with "no user unifi-drive"
check "nothing changed" nothing_changed

echo "== unit template missing"
new_case
mv "$BASE/units/$UNIT" "$ROOT/unit.moved"
run_install
check "stops, names deploy.sh" failed_with "deploy.sh"
check "nothing changed" nothing_changed

echo "== Drive volume not mounted"
new_case
mv "$STATE/mounted" "$STATE/unmounted"
run_install
check "stops, names the volume" failed_with "/volume/$UUID is not mounted"
check "nothing changed" nothing_changed

echo "== shared drive not created in Drive"
new_case
write_settings other 9000 unas.lan
run_install
check "stops, names the shared drive" failed_with "no shared drive named 'other'"
check "nothing changed" nothing_changed
check "shared drive not created by the script" test ! -e "$ROOT/volume/$UUID/.srv/.unifi-drive/other"

echo "== shared drive not writable by Drive"
new_case
mv "$STATE/writable" "$STATE/read-only"
run_install
check "stops, names the user" failed_with "unifi-drive cannot write"
check "nothing changed" nothing_changed

echo "== a file named buckets at the root of the shared drive"
new_case
touch "$BUCKETS"
run_install
check "stops, names the folder" failed_with "exists and is not a folder"
check "nothing changed" nothing_changed
check "file left as it was" test -f "$BUCKETS" -a ! -s "$BUCKETS"

echo "== a link named buckets at the root of the shared drive"
new_case
mkdir "$ROOT/elsewhere" && ln -s "$ROOT/elsewhere" "$BUCKETS"
run_install
check "stops, names the folder" failed_with "exists and is not a folder"
check "nothing changed" nothing_changed
check "nothing written behind the link" test -z "$(ls -A "$ROOT/elsewhere")"

echo "== folder of the buckets not writable by Drive"
new_case
mkdir "$BUCKETS" && touch "$STATE/buckets-read-only"
run_install
check "stops, names the user and the folder" failed_with "unifi-drive cannot write to .*/buckets"
check "nothing changed" nothing_changed

echo "== not root"
new_case
echo 1000 > "$STATE/uid"
run_install
check "stops" failed_with "must run as root"
check "nothing changed" nothing_changed

echo "failures: $failures"
[ "$failures" -eq 0 ]
