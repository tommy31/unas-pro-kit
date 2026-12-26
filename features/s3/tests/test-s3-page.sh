#!/bin/bash
# Test the API of the S3 page for real: unas-kitd, built from platform/server/, talks to the rclone release the NAS
# ships, started with the options of features/s3/nas/units/unas-s3.service, and curl plays nginx and the page.
# Usage, from the root of the repository (the container is disposable):
#   docker build -q -t unas-s3-page-test -f features/s3/tests/s3-page.Dockerfile features/s3/tests
#   docker run --rm -v "$PWD:/repo:ro" unas-s3-page-test bash /repo/features/s3/tests/test-s3-page.sh
set -uo pipefail

REPO=$(cd "$(dirname "$0")/../../.." && pwd)
UNIT=$REPO/features/s3/nas/units/unas-s3.service
PORT=9000
# nginx strips /proxy/drive before it passes a call on to the service.
API=http://127.0.0.1:16090/api/v2/iscsi/ext/s3
KEY_ID=PAGETESTKEY00000001
# What the page may send in one object, and a size above what a server could hold in memory unnoticed.
BIG_MIB=64
SLOW_SECONDS=14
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

# Stop on a missing precondition, with what to do about it.
need() { echo "test-s3-page: $1" >&2; exit 2; }

# Call the API as nginx does for a user of the given role. A change carries the CSRF token of the session.
# Usage: api <role> <method> <path> [curl options]. Prints the status after the body.
api() {
    local role=$1 method=$2 path=$3
    shift 3
    curl -s -m 60 -X "$method" -w '\n%{http_code}' -H 'X-UserId: tester' -H "X-UserRole: $role" \
        -H 'X-Expected-Csrf-Token: token' -H 'X-Provided-Csrf-Token: token' "$@" "$API/$path"
}

# Say whether a call answers with a status and holds a text. Usage: answers <status> <text> <role> <method> <path> [...]
answers() {
    local status=$1 text=$2 out
    shift 2
    out=$(api "$@")
    [ "$(tail -n 1 <<<"$out")" = "$status" ] && grep -qF -- "$text" <<<"$out"
}

same_content() { [ "$(sha256sum < "$1")" = "$(sha256sum < "$2")" ]; }
quiet() { "$@" > /dev/null 2>&1; }
peak_mib() { awk '/^VmHWM:/ { print int($2 / 1024) }' "/proc/$1/status"; }

# Wait until a local port answers, for at most twenty seconds.
wait_port() {
    local tries=0
    until (exec 3<>"/dev/tcp/127.0.0.1/$1") 2>/dev/null; do
        tries=$((tries + 1))
        [ "$tries" -lt 100 ] || return 1
        sleep 0.2
    done
}

# Create what s3-install.sh creates on the NAS: the certificate, one key pair, the settings.
prepare() {
    mkdir -p "$WORK/s3" "$WORK/configfs" "$WORK/luns" "$ROOT/2004/01" "$ROOT/#recycle" "$ROOT/family_videos"
    : > "$WORK/helper.py"
    head -c 4096 /dev/urandom > "$ROOT/2004/01/IMG_0001.JPG"
    head -c 1000 /dev/urandom > "$ROOT/2004/01/IMG_0002.JPG"
    head -c 10 /dev/urandom > "$ROOT/#recycle/old.txt"
    openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:prime256v1 -noenc -days 2 -subj /CN=unas.test \
        -addext 'subjectAltName=DNS:unas.test,IP:127.0.0.1' -addext 'basicConstraints=critical,CA:FALSE' \
        -keyout "$WORK/s3/tls.key" -out "$WORK/s3/tls.crt" 2>/dev/null || need "openssl could not create the certificate"
    SECRET=$(openssl rand -hex 20) || need "openssl could not draw a secret"
    printf "RCLONE_AUTH_KEY='\"%s,%s\"'\n" "$KEY_ID" "$SECRET" > "$WORK/s3/auth.env"
    printf 'S3_SHARE=S3\nS3_PORT=%s\nS3_HOSTS=unas.test,127.0.0.1\n' "$PORT" > "$WORK/settings.env"
}

# Start rclone with the options of the unit, on the test folder, and unas-kitd built from the repository.
start() {
    local line
    line=$(grep -m 1 '^ExecStart=' "$UNIT") || need "no ExecStart in $UNIT"
    line=${line#ExecStart=}
    line=${line//%d/$WORK/s3}
    line=${line//@S3_PORT@/$PORT}
    # The last word is the folder served on the NAS: the test serves its own.
    line="${line% *} $ROOT"
    # shellcheck disable=SC1091,SC2086  # the file holds one assignment; the options of the unit are words.
    (. "$WORK/s3/auth.env" && export RCLONE_AUTH_KEY && exec $line) > "$WORK/rclone.log" 2>&1 &
    RCLONE_PID=$!
    wait_port "$PORT" || { cat "$WORK/rclone.log"; need "rclone did not start"; }
    "$WORK/unas-kitd" -listen 127.0.0.1:16090 -configfs "$WORK/configfs" \
        -pool-id 11111111-2222-3333-4444-555555555555 -write-roles owner -lun-dir "$WORK/luns" -helper "$WORK/helper.py" \
        -s3-settings "$WORK/settings.env" -s3-dir "$WORK/s3" > "$WORK/service.log" 2>&1 &
    SERVICE_PID=$!
    wait_port 16090 || { cat "$WORK/service.log"; need "unas-kitd did not start"; }
}

# Stop what the test started.
stop() {
    kill "${SERVICE_PID:-}" "${RCLONE_PID:-}" 2>/dev/null
    wait 2>/dev/null
}

# Read what the page reads: state, buckets, folders, sizes.
check_reads() {
    check "status says running and names the buckets folder" answers 200 '"state":"running"' owner GET status
    check "status names the folder of the buckets" answers 200 '"folder":"buckets"' owner GET status
    check "status gives the key id" answers 200 "\"keyIds\":[\"$KEY_ID\"]" owner GET status
    check "status never gives the secret" bash -c "! grep -qF '$SECRET' <<<\"\$(curl -s -H 'X-UserId: t' -H 'X-UserRole: owner' $API/status)\""
    check "a role that is not allowed reads nothing" answers 403 '' viewer GET buckets
    check "buckets lists a folder named as a year" answers 200 '"name":"2004"' owner GET buckets
    check "buckets lists a folder whose name starts with #" answers 200 '"name":"#recycle"' owner GET buckets
    check "buckets lists a folder with an underscore" answers 200 '"name":"family_videos"' owner GET buckets
    check "objects of a bucket gives its folders" answers 200 '"folders":["01/"]' owner GET 'buckets/2004/objects?prefix='
    check "objects of a folder gives its objects with their size" answers 200 '"key":"01/IMG_0001.JPG","size":4096' owner GET 'buckets/2004/objects?prefix=01%2F'
    check "a bucket whose name starts with # opens" answers 200 '"key":"old.txt","size":10' owner GET 'buckets/%23recycle/objects?prefix='
    check "usage counts the objects and their bytes" answers 200 '"objects":2,"bytes":5096,"complete":true' owner GET 'buckets/2004/usage'
    check "usage of an empty bucket is zero" answers 200 '"objects":0,"bytes":0,"complete":true' owner GET 'buckets/family_videos/usage'
    check "a bucket that does not exist is not found" answers 404 '' owner GET 'buckets/nothing-here/objects?prefix='
    check "the certificate is the one of the server" bash -c "curl -s -H 'X-UserId: t' -H 'X-UserRole: owner' $API/certificate | cmp -s - '$WORK/s3/tls.crt'"
}

# Create a bucket, send objects, read them back, as the page does.
check_changes() {
    local key='dossier%20%C3%A9t%C3%A9/fichier%201%2B2.bin' file="$ROOT/page-test/dossier été/fichier 1+2.bin"
    head -c $((5 << 20)) /dev/urandom > "$WORK/five.bin"
    check "create a bucket" answers 200 '"name":"page-test"' owner POST buckets -H 'Content-Type: application/json' -d '{"name":"page-test"}'
    check "the bucket is a folder of the served folder" test -d "$ROOT/page-test"
    check "the same name again is refused" answers 409 '' owner POST buckets -H 'Content-Type: application/json' -d '{"name":"page-test"}'
    check "a name outside the S3 rules is refused" answers 400 '' owner POST buckets -H 'Content-Type: application/json' -d '{"name":"Bad_Name"}'
    check "a change without the CSRF token is refused" bash -c "[ \"\$(curl -s -o /dev/null -w '%{http_code}' -X PUT -H 'X-UserId: t' -H 'X-UserRole: owner' -H 'X-Expected-Csrf-Token: token' --data-binary @'$WORK/five.bin' '$API/buckets/page-test/object?key=no.bin')\" = 403 ]"
    check "a change by a role that is not allowed is refused" answers 403 '' viewer PUT 'buckets/page-test/object?key=no.bin' --data-binary "@$WORK/five.bin"
    check "the refused objects were not written" test ! -e "$ROOT/page-test/no.bin"
    check "upload an object whose key has spaces, accents and a plus" answers 200 '"bytes":5242880' owner PUT "buckets/page-test/object?key=$key" --data-binary "@$WORK/five.bin"
    check "the object is the file, with the same content" same_content "$WORK/five.bin" "$file"
    check "exists says yes for it" answers 200 '"exists":true' owner GET "buckets/page-test/exists?key=$key"
    check "exists says no for another key" answers 200 '"exists":false' owner GET 'buckets/page-test/exists?key=absent.bin'
    check "the listing shows its folder" answers 200 '"folders":["dossier été/"]' owner GET 'buckets/page-test/objects?prefix='
    api owner GET "buckets/page-test/object?key=$key" -D "$WORK/headers" -o "$WORK/back.bin" > /dev/null
    check "download gives the same content" same_content "$WORK/five.bin" "$WORK/back.bin"
    check "download is an attachment that the browser must not interpret" bash -c "grep -qi '^content-disposition: attachment' '$WORK/headers' && grep -qi '^x-content-type-options: nosniff' '$WORK/headers'"
    : > "$WORK/empty.bin"
    check "upload an empty object" answers 200 '"bytes":0' owner PUT 'buckets/page-test/object?key=empty.bin' --data-binary "@$WORK/empty.bin"
    check "the empty object is an empty file" test -f "$ROOT/page-test/empty.bin" -a ! -s "$ROOT/page-test/empty.bin"
}

# A large object and a slow one: the service must pass them on, not hold them, and not cut them at ten seconds.
check_transfers() {
    local before after
    head -c $((BIG_MIB << 20)) /dev/urandom > "$WORK/big.bin"
    before=$(peak_mib "$SERVICE_PID")
    check "upload $BIG_MIB MiB" answers 200 "\"bytes\":$((BIG_MIB << 20))" owner PUT 'buckets/page-test/object?key=big.bin' --data-binary "@$WORK/big.bin"
    check "the large object has the same content" same_content "$WORK/big.bin" "$ROOT/page-test/big.bin"
    after=$(peak_mib "$SERVICE_PID")
    echo "     memory peak of unas-kitd: $before MiB before, $after MiB after"
    check "the service did not hold the object in memory" test "$((after - before))" -lt $((BIG_MIB / 2))
    head -c $((SLOW_SECONDS << 20)) /dev/urandom > "$WORK/slow.bin"
    check "an upload that lasts $SLOW_SECONDS s is not cut" answers 200 "\"bytes\":$((SLOW_SECONDS << 20))" owner PUT 'buckets/page-test/object?key=slow.bin' --limit-rate 1M --data-binary "@$WORK/slow.bin"
    api owner GET 'buckets/page-test/object?key=slow.bin' --limit-rate 1M -o "$WORK/slow.back" > /dev/null
    check "a download that lasts $SLOW_SECONDS s is not cut" same_content "$WORK/slow.bin" "$WORK/slow.back"
    curl -s -m 3 -o /dev/null -X PUT --limit-rate 1M -H 'X-UserId: tester' -H 'X-UserRole: owner' -H 'X-Expected-Csrf-Token: token' \
        -H 'X-Provided-Csrf-Token: token' --data-binary "@$WORK/slow.bin" "$API/buckets/page-test/object?key=cut.bin"
    sleep 2
    check "an upload cut by the browser leaves no object" answers 200 '"exists":false' owner GET 'buckets/page-test/exists?key=cut.bin'
    echo "     left in the folder by the cut upload: $(find "$ROOT/page-test" -maxdepth 1 -name 'cut.bin*' | wc -l) file(s)"
}

# Delete an object, a folder, a bucket, with the number of objects the user was shown.
check_removals() {
    check "delete an object" answers 200 '' owner DELETE 'buckets/page-test/object?key=empty.bin'
    check "its file is gone" test ! -e "$ROOT/page-test/empty.bin"
    check "a folder is not deleted when the count has changed" answers 409 '' owner DELETE 'buckets/page-test/objects?prefix=dossier%20%C3%A9t%C3%A9%2F&expect=7'
    check "its object is still there" test -f "$ROOT/page-test/dossier été/fichier 1+2.bin"
    check "a folder is deleted with the right count" answers 200 '"deleted":1' owner DELETE 'buckets/page-test/objects?prefix=dossier%20%C3%A9t%C3%A9%2F&expect=1'
    check "its directory is gone" test ! -e "$ROOT/page-test/dossier été"
    check "a bucket is not deleted when the count has changed" answers 409 '' owner DELETE 'buckets/page-test?expect=0'
    check "a bucket is deleted with the right count" answers 200 '"deleted":2' owner DELETE 'buckets/page-test?expect=2'
    check "its directory is gone" test ! -e "$ROOT/page-test"
    check "the other buckets were not touched" test -f "$ROOT/2004/01/IMG_0001.JPG" -a -f "$ROOT/#recycle/old.txt"
}

# What the journal keeps, and what the page gets when the S3 server is down.
check_journal_and_stop() {
    check "the journal names the upload, its object and its user" grep -q 'level=INFO msg=applied method=PUT .*big\.bin.* user=tester' "$WORK/service.log"
    check "the secret is not in the journal" bash -c "! grep -qF '$SECRET' '$WORK/service.log'"
    kill "$RCLONE_PID" && wait "$RCLONE_PID" 2>/dev/null
    check "status says stopped when the S3 server is down" answers 200 '"state":"stopped"' owner GET status
    check "a listing says the server is not running" answers 503 'ErrS3Stopped' owner GET buckets
}

command -v rclone > /dev/null || need "rclone not found: run in the image of tests/s3-page.Dockerfile"
command -v go > /dev/null || need "go not found: run in the image of tests/s3-page.Dockerfile"
[ -r "$UNIT" ] || need "$UNIT not found: mount the repository"
WORK=$(mktemp -d) || need "no temporary directory"
ROOT=$WORK/root
trap stop EXIT
# The repository is mounted read-only: the service is built from a copy.
cp -R "$REPO/platform/server" "$WORK/src" || need "cannot copy $REPO/platform/server"
(cd "$WORK/src" && go build -o "$WORK/unas-kitd" ./cmd/unas-kitd) || need "unas-kitd does not build"
prepare
start
rclone version | head -n 1
check_reads
check_changes
check_transfers
check_removals
check_journal_and_stop
echo "failures: $failures"
[ "$failures" -eq 0 ]
