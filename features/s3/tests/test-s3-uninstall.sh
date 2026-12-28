#!/bin/bash
# Test s3-uninstall.sh against a fake systemctl. Each case runs a copy of the script pointed at its own
# temporary root: nothing is written outside it.
# Usage (the script under test requires root, so run it in a container):
#   docker run --rm -v "$PWD:/repo:ro" debian:trixie bash /repo/features/s3/tests/test-s3-uninstall.sh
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

# Start a case: a NAS root with the S3 server installed next to the iSCSI integration, one object in the
# shared drive, a fake systemctl, and a copy of s3-uninstall.sh that only knows this root.
new_case() {
    local name
    ROOT=$(mktemp -d)
    BASE=$ROOT/persistent/unas-kit
    S3DIR=$BASE/s3
    UNITDIR=$ROOT/etc/systemd/system
    OBJECT=$ROOT/volume/$UUID/.srv/.unifi-drive/s3/.data/buckets/backups/object.bin
    CALLS=$ROOT/calls
    STATE=$ROOT/state
    BIN=$ROOT/bin
    mkdir -p "$S3DIR" "$UNITDIR" "$(dirname "$OBJECT")" "$STATE" "$BIN"
    echo "object" > "$OBJECT"
    touch "$BASE/settings.env" "$BASE/s3-install.sh" "$UNITDIR/$UNIT" "$UNITDIR/unas-kitd.service"
    for name in tls.crt tls.key auth.env; do
        touch "$S3DIR/$name"
    done
    : > "$CALLS"
    fake systemctl "[ ! -e '$STATE/cannot-stop' ] || exit 1"
    sed -e "s#/persistent/#$ROOT/persistent/#g" -e "s#/etc/#$ROOT/etc/#g" "$NAS/s3-uninstall.sh" > "$ROOT/s3-uninstall.sh"
}

# Run the copy under test with the fake commands first in the PATH.
run_uninstall() {
    PATH="$BIN:$PATH" bash "$ROOT/s3-uninstall.sh" "$@" > "$ROOT/output" 2>&1
    STATUS=$?
}

# Tell whether no command of the copy under test names a system path outside its root.
confined() { ! grep -qE "(^|[ =\"'])/(persistent|etc|mnt|volume|usr)(/|\$| )" < <(grep -v '^ *#' "$ROOT/s3-uninstall.sh"); }

# Tell whether the script succeeded.
succeeded() { [ "$STATUS" -eq 0 ]; }

# Tell whether the script stopped with status 1 and an error naming the given text.
failed_with() { [ "$STATUS" -eq 1 ] && grep -q "ERROR: .*$1" "$ROOT/output"; }

# Tell whether the first command line was run before the second one.
before() {
    local first second
    first=$(grep -nxF -- "$1" "$CALLS" | head -n 1 | cut -d: -f1)
    second=$(grep -nxF -- "$2" "$CALLS" | head -n 1 | cut -d: -f1)
    [ -n "$first" ] && [ -n "$second" ] && [ "$first" -lt "$second" ]
}

# Tell whether the S3 server is exactly as the case started: unit, certificate and key pairs in place.
nothing_removed() { [ -e "$UNITDIR/$UNIT" ] && [ -e "$S3DIR/tls.crt" ] && [ -e "$S3DIR/tls.key" ] && [ -e "$S3DIR/auth.env" ]; }

# Tell whether what does not belong to the S3 server is untouched: the objects, the iSCSI unit, the settings.
rest_untouched() { grep -qx object "$OBJECT" && [ -e "$UNITDIR/unas-kitd.service" ] && [ -e "$BASE/settings.env" ] && [ -e "$BASE/s3-install.sh" ]; }

[ "$(id -u)" -eq 0 ] || { echo "run as root, in a container (see the header)"; exit 2; }
[ -r "$NAS/s3-uninstall.sh" ] || { echo "$NAS/s3-uninstall.sh not found"; exit 2; }

echo "== installed and running"
new_case
check "copy under test writes nowhere outside its root" confined
run_uninstall
check "exit status 0" succeeded
check "server stopped and disabled, then systemd reloaded" before "systemctl disable --now $UNIT" "systemctl daemon-reload"
check "unit removed" test ! -e "$UNITDIR/$UNIT"
check "certificate, private key and key pairs removed with their directory" test ! -e "$S3DIR"
check "objects, iSCSI unit, scripts and settings untouched" rest_untouched

echo "== a unit an older version installed for the S3 server"
new_case
cp "$NAS/../../../platform/nas/kit-installed.sh" "$BASE/"
printf '%s\n' "$UNIT" unas-s3-old.service > "$BASE/installed-units.s3"
touch "$UNITDIR/unas-s3-old.service"
run_uninstall
check "exit status 0" [ "$STATUS" -eq 0 ]
check "the unit of the older version is removed" test ! -e "$UNITDIR/unas-s3-old.service"
check "the list of the units is removed" test ! -e "$BASE/installed-units.s3"
check "the unit of another service is kept" test -e "$UNITDIR/unas-kitd.service"

echo "== run again on the same NAS"
: > "$CALLS"
run_uninstall
check "exit status 0" succeeded
check "systemd left alone" test ! -s "$CALLS"
check "objects, iSCSI unit, scripts and settings untouched" rest_untouched

echo "== after a firmware update: unit gone, credentials still in /persistent"
new_case
mv "$UNITDIR/$UNIT" "$ROOT/unit.moved"
run_uninstall
check "exit status 0" succeeded
check "systemd left alone" test ! -s "$CALLS"
check "credentials removed" test ! -e "$S3DIR"

echo "== a file of someone else in the credentials directory"
new_case
echo "notes" > "$S3DIR/notes.txt"
run_uninstall
check "stops, names the directory" failed_with "$S3DIR holds files this integration did not create"
check "the file is kept" grep -qx notes "$S3DIR/notes.txt"
check "the credentials are removed" test ! -e "$S3DIR/tls.key" -a ! -e "$S3DIR/auth.env"

echo "== the server cannot be stopped"
new_case
touch "$STATE/cannot-stop"
run_uninstall
check "stops, names the unit" failed_with "cannot stop $UNIT"
check "nothing removed" nothing_removed

echo "== an argument"
new_case
run_uninstall --delete-objects
check "stops, gives the usage" failed_with "usage: s3-uninstall.sh"
check "nothing removed" nothing_removed
check "systemd left alone" test ! -s "$CALLS"

echo "== not root"
new_case
fake id "echo 1000"
run_uninstall
check "stops" failed_with "must run as root"
check "nothing removed" nothing_removed

echo "failures: $failures"
[ "$failures" -eq 0 ]
