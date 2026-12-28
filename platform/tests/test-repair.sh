#!/bin/bash
# Test kit-repair.sh against fake dpkg, mountpoint, load-modules.sh and install.sh. Each case runs a
# copy of the script pointed at its own temporary root: nothing is written outside it.
# Usage (the script under test requires root, so run it in a container):
#   docker run --rm -v "$PWD:/repo:ro" debian:trixie bash /repo/platform/tests/test-repair.sh
set -uo pipefail

REPO=$(cd "$(dirname "$0")/../.." && pwd)
NAS=$REPO/platform/nas
UUID=11111111-2222-3333-4444-555555555555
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

# Start a case: a NAS after a firmware update. The kit is in /persistent with two packages kept, the
# Drive volume is mounted and targetctl is gone. The fake dpkg brings targetctl back.
new_case() {
    ROOT=$(mktemp -d)
    BASE=$ROOT/persistent/unas-kit
    CALLS=$ROOT/calls
    STATE=$ROOT/state
    BIN=$ROOT/bin
    mkdir -p "$BASE/modules/$(uname -r)" "$BASE/packages" "$STATE" "$BIN"
    printf 'POOL_UUID=%s\n' "$UUID" > "$BASE/settings.env"
    echo one > "$BASE/packages/python3-rtslib-fb_2.1.76-3_all.deb"
    echo two > "$BASE/packages/targetcli-fb_1%3a2.1.53-1.3_all.deb"
    (cd "$BASE/packages" && sha256sum -- *.deb > SHA256SUMS)
    : > "$CALLS"
    touch "$STATE/mounted"
    printf 'echo "load-modules" >> "%s"\n[ ! -e "%s/modules-refused" ]\n' "$CALLS" "$STATE" > "$BASE/load-modules.sh"
    printf 'echo "install" >> "%s"\n[ ! -e "%s/install-fails" ]\n' "$CALLS" "$STATE" > "$BASE/install.sh"
    printf '#!/bin/sh\n[ -e "%s/mounted" ]\n' "$STATE" > "$BIN/mountpoint"
    printf '#!/bin/sh\necho "dpkg $*" >> "%s"\n[ ! -e "%s/dpkg-fails" ] || exit 1\nprintf "#!/bin/sh\\n" > "%s/targetctl"; chmod 755 "%s/targetctl"\n' "$CALLS" "$STATE" "$BIN" "$BIN" > "$BIN/dpkg"
    printf '#!/bin/sh\nexit 0\n' > "$BIN/sleep"
    chmod 755 "$BIN"/*
    sed -e "s#/persistent/#$ROOT/persistent/#g" -e "s#/volume/#$ROOT/volume/#g" -e "s#^VOLUME_WAIT=.*#VOLUME_WAIT=10#" \
        "$NAS/kit-repair.sh" > "$ROOT/kit-repair.sh"
}

# Run the copy under test with the fake commands first in the PATH.
run_repair() {
    PATH="$BIN:$PATH" bash "$ROOT/kit-repair.sh" > "$ROOT/output" 2>&1
    STATUS=$?
}

# Tell whether the script succeeded.
succeeded() { [ "$STATUS" -eq 0 ]; }

# Tell whether the script stopped with status 1 and an error naming the given text.
failed_with() { [ "$STATUS" -eq 1 ] && grep -q "ERROR: repair: .*$1" "$ROOT/output"; }

# Tell whether nothing was loaded, installed or run.
nothing_done() { [ ! -s "$CALLS" ]; }

[ "$(id -u)" -eq 0 ] || { echo "run as root, in a container (see the header)"; exit 2; }
[ -r "$NAS/kit-repair.sh" ] || { echo "$NAS/kit-repair.sh not found"; exit 2; }
! command -v targetctl >/dev/null || { echo "targetctl is installed here: run in a plain container"; exit 2; }

echo "== after a firmware update: the packages kept are installed, then install.sh runs"
new_case
check "copy under test writes nowhere outside its root" sh -c "! grep -v '^ *#' '$ROOT/kit-repair.sh' | grep -qE \"(^|[ =\\\"'])/(persistent|etc|mnt|volume)(/|\\\$| )\""
run_repair
check "exit status 0" succeeded
check "modules loaded, then dpkg, then install.sh" test "$(cut -d' ' -f1 "$CALLS" | tr '\n' ' ')" = "load-modules dpkg install "
check "dpkg installs the two packages kept, and nothing else" grep -qx "dpkg -i $BASE/packages/python3-rtslib-fb_2.1.76-3_all.deb $BASE/packages/targetcli-fb_1%3a2.1.53-1.3_all.deb" "$CALLS"
check "it says it is done" grep -q "repair: done" "$ROOT/output"

echo "== run again: nothing to repair"
: > "$CALLS"
run_repair
check "exit status 0" succeeded
check "nothing done" nothing_done
check "it says so" grep -q "nothing to repair" "$ROOT/output"

echo "== another kernel: stops before anything"
new_case
mv "$BASE/modules/$(uname -r)" "$BASE/modules/another-kernel"
run_repair
check "stops, names the build" failed_with "no modules for the kernel.*build them again"
check "nothing done" nothing_done

echo "== no packages kept: stops, names the commands"
new_case
mv "$BASE/packages" "$ROOT/packages.moved"
run_repair
check "stops, names apt-get" failed_with "no packages kept.*apt-get install"
check "nothing done" nothing_done

echo "== a package changed since it was kept: stops before dpkg"
new_case
echo tampered >> "$BASE/packages/targetcli-fb_1%3a2.1.53-1.3_all.deb"
run_repair
check "stops, names the sum" failed_with "does not match its sum"
check "nothing done" nothing_done

echo "== a list of sums that names something else than a package: stops"
for name in "../../etc/passwd" "/bin/sh" "-i.deb" "sub/x.deb"; do
    new_case
    echo "0000  $name" >> "$BASE/packages/SHA256SUMS"
    run_repair
    check "'$name' refused" failed_with "which is not a package file"
    check "nothing done" nothing_done
done
new_case
mv "$BASE/packages/python3-rtslib-fb_2.1.76-3_all.deb" "$ROOT/real.deb"
ln -s "$ROOT/real.deb" "$BASE/packages/python3-rtslib-fb_2.1.76-3_all.deb"
run_repair
check "a link in the place of a package refused" failed_with "missing or not a plain file"
check "nothing done" nothing_done

echo "== wrong settings: stops"
new_case
echo "POOL_UUID=../../x" > "$BASE/settings.env"
run_repair
check "stops, names the setting" failed_with "POOL_UUID.*is not a pool identifier"
check "nothing done" nothing_done

echo "== the Drive volume never comes: stops after the wait, before dpkg"
new_case
rm "$STATE/mounted"
run_repair
check "stops, names the volume and the wait" failed_with "is not mounted after 10s"
check "nothing done" nothing_done

echo "== the modules do not load: stops before dpkg"
new_case
touch "$STATE/modules-refused"
run_repair
check "stops, names the journal" failed_with "the kernel modules do not load"
check "dpkg not run" sh -c "! grep -q '^dpkg' '$CALLS'"

echo "== dpkg fails: stops before install.sh"
new_case
touch "$STATE/dpkg-fails"
run_repair
check "stops, names the commands by hand" failed_with "dpkg did not install the packages kept"
check "install.sh not run" sh -c "! grep -q '^install' '$CALLS'"

echo "== install.sh fails: told, with the packages back"
new_case
touch "$STATE/install-fails"
run_repair
check "stops, names install.sh" failed_with "the packages are back, but install.sh failed"

echo
if [ "$failures" -eq 0 ]; then
    echo "all checks passed"
else
    echo "$failures check(s) failed"
fi
exit "$((failures > 0))"
