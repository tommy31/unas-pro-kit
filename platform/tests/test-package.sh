#!/bin/bash
# Test package.sh, and the signature a release puts on what it makes, with a key made for the test.
# Each case packages from its own copy of the repository.
# Usage (GNU tar, sha256sum and openssl are needed):
#   docker run --rm -v "$PWD:/repo:ro" golang:1.26 bash /repo/platform/tests/test-package.sh
set -uo pipefail

REPO=$(cd "$(dirname "$0")/../.." && pwd)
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

# Start a case: a copy of the sources with a built service binary and interface override.
new_case() {
    TREE=$(mktemp -d)
    mkdir -p "$TREE/out/ui"
    cp "$REPO/package.sh" "$TREE/"
    cp -R "$REPO/platform" "$REPO/features" "$TREE/"
    printf 'POOL_UUID=11111111-2222-3333-4444-555555555555\n' > "$TREE/platform/nas/settings.env"
    printf '#!/bin/sh\n' > "$TREE/out/ui/unas-kitd"
    printf '#!/bin/sh\n' > "$TREE/out/ui/unas-secretsd"
    chmod 755 "$TREE/out/ui/unas-kitd" "$TREE/out/ui/unas-secretsd"
    echo "// override" > "$TREE/out/ui/unas-kit-override.js"
    (cd "$TREE/out/ui" && sha256sum unas-kit-override.js > unas-kit-override.js.sha256)
    OUT=$TREE/out/release
}

# List the paths of the archive of the case, whole: a reader that stops early would fail the pipe.
listing() { tar -tzf "$OUT/unas-pro-kit-v1.2.3.tar.gz"; }
# Tell whether the archive of the case holds this path.
holds() { grep -q -x -- "$1" <<< "$(listing)"; }
# Tell whether no path of the archive matches this pattern.
holds_no() { ! grep -q -E -- "$1" <<< "$(listing)"; }
# Tell whether package.sh refuses these arguments with this text.
refuses() {
    local text=$1
    shift
    ! "$TREE/package.sh" "$@" > "$TREE/refusal" 2>&1 && grep -q -- "$text" "$TREE/refusal"
}

new_case
# The copy of the sources is not a git repository: the date of the files comes from here.
export SOURCE_DATE_EPOCH=1700000000
check "a release is packaged" "$TREE/package.sh" v1.2.3
check "the scripts are at the root" holds install.sh
check "the units are in units/" holds units/unas-kitd.service
check "the nginx rules are in nginx/" holds nginx/shared-runnable-iscsi-api.conf
check "the service binary is in ui/" holds ui/unas-kitd
check "the binary of the Secrets API is in ui/" holds ui/unas-secretsd
check "the manifest lists the binary of the Secrets API" bash -c "tar -xzOf '$OUT/unas-pro-kit-v1.2.3.tar.gz' ui/MANIFEST | grep -qx ui/unas-secretsd"
check "the interface override and its mark are in ui/" holds ui/unas-kit-override.js.sha256
check "the helper of LIO is in ui/" holds ui/lio_apply.py
check "the key that verifies the next release is at the root" holds release-key.pub
check "the units of the update are in units/" holds units/unas-kit-update.path
# The files of the archive, without its directories, as its manifest must list them.
files_of_the_archive() { listing | grep -v '/$' | LC_ALL=C sort; }
check "the manifest lists every file of the archive, itself included, and nothing else" test "$(tar -xzOf "$OUT/unas-pro-kit-v1.2.3.tar.gz" ui/MANIFEST)" = "$(files_of_the_archive)"
check "the manifest names itself and the release" bash -c "tar -xzOf '$OUT/unas-pro-kit-v1.2.3.tar.gz' ui/MANIFEST | grep -cxE 'ui/MANIFEST|VERSION' | grep -qx 2"
check "the archive tells its release" test "$(tar -xzOf "$OUT/unas-pro-kit-v1.2.3.tar.gz" VERSION)" = v1.2.3
check "the settings of one NAS are left out" holds_no 'settings\.env$'
check "the kernel modules are left out" holds_no '^modules/|\.ko$'
check "every file belongs to root" test "$(tar -tvzf "$OUT/unas-pro-kit-v1.2.3.tar.gz" | awk '{print $2}' | sort -u)" = 0/0
check "the sums match the archive" bash -c "cd '$OUT' && sha256sum --quiet -c SHA256SUMS"
first=$(cat "$OUT/SHA256SUMS")
sleep 1
"$TREE/package.sh" v1.2.3 > /dev/null
check "the same sources give the same archive" test "$first" = "$(cat "$OUT/SHA256SUMS")"

# The signature of a release: an Ed25519 key signs SHA256SUMS, and its public half verifies it.
openssl genpkey -algorithm ed25519 -out "$TREE/key.pem" 2> /dev/null
openssl pkey -in "$TREE/key.pem" -pubout -out "$TREE/key.pub"
check "the sums are signed" openssl pkeyutl -sign -inkey "$TREE/key.pem" -rawin -in "$OUT/SHA256SUMS" -out "$OUT/SHA256SUMS.sig"
verify() { openssl pkeyutl -verify -pubin -inkey "$TREE/key.pub" -rawin -in "$OUT/SHA256SUMS" -sigfile "$OUT/SHA256SUMS.sig" > /dev/null 2>&1; }
check "the signature is verified with the public key" verify
echo "tampered" >> "$OUT/SHA256SUMS"
check "changed sums are refused" bash -c "! openssl pkeyutl -verify -pubin -inkey '$TREE/key.pub' -rawin -in '$OUT/SHA256SUMS' -sigfile '$OUT/SHA256SUMS.sig' > /dev/null 2>&1"

new_case
check "no version is refused" refuses "usage"
check "a version that is not a release is refused" refuses "must look like" 1.2.3
check "a version with a path is refused" refuses "must look like" "v1.2.3/../x"
mv "$TREE/out/ui/unas-kitd" "$TREE/out/ui/unas-kitd.away"
check "a missing service binary is refused" refuses "missing out/ui/unas-kitd" v1.2.3
mv "$TREE/out/ui/unas-kitd.away" "$TREE/out/ui/unas-kitd"
mv "$TREE/out/ui/unas-secretsd" "$TREE/out/ui/unas-secretsd.away"
check "a missing binary of the Secrets API is refused" refuses "missing out/ui/unas-secretsd" v1.2.3
mv "$TREE/out/ui/unas-secretsd.away" "$TREE/out/ui/unas-secretsd"
echo "// changed" > "$TREE/out/ui/unas-kit-override.js"
check "an override that does not match its mark is refused" refuses "does not match its mark" v1.2.3

echo "failures: $failures"
[ "$failures" -eq 0 ]
