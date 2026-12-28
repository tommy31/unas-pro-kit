#!/bin/bash
# Test deploy.sh against a fake ssh that runs the remote commands in this container, which plays the NAS.
# Each case deploys from its own copy of the repository.
# Usage (deploy.sh writes to /persistent/unas-kit, so run it in a disposable container):
#   docker run --rm -v "$PWD:/repo:ro" debian:trixie bash /repo/platform/tests/test-deploy.sh
set -uo pipefail

REPO=$(cd "$(dirname "$0")/../.." && pwd)
BASE=/persistent/unas-kit
KERNEL=$(uname -r)
SCRIPTS="install.sh kit-repair.sh load-modules.sh nginx-apply.sh create-lun-storage.sh uninstall.sh s3-install.sh s3-uninstall.sh secrets-install.sh secrets-restore.sh secrets-uninstall.sh"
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

# Start a case: a repository holding the sources, filled-in settings, a built service binary and
# modules built for the kernel of the "NAS", plus a fake ssh that records its arguments.
new_case() {
    TREE=$(mktemp -d)
    CALLS=$TREE/ssh.calls
    BIN=$TREE/bin
    mkdir -p "$TREE/out/ui" "$TREE/out/modules/$KERNEL" "$BIN"
    cp "$REPO/deploy.sh" "$TREE/"
    cp -R "$REPO/platform" "$REPO/features" "$TREE/"
    printf 'POOL_UUID=11111111-2222-3333-4444-555555555555\n' > "$TREE/platform/nas/settings.env"
    chmod 644 "$TREE/platform/nas/settings.env"
    printf '#!/bin/sh\n' > "$TREE/out/ui/unas-kitd"
    chmod 755 "$TREE/out/ui/unas-kitd"
    # What platform/ui/build.js makes: deploy.sh copies the script and its mark as they are.
    echo "// override of $TREE" > "$TREE/out/ui/unas-kit-override.js"
    (cd "$TREE/out/ui" && sha256sum unas-kit-override.js > unas-kit-override.js.sha256)
    for name in target_core_mod target_core_file iscsi_target_mod; do
        echo "module $name of $TREE" > "$TREE/out/modules/$KERNEL/$name.ko"
    done
    (cd "$TREE/out/modules/$KERNEL" && sha256sum ./*.ko > SHA256SUMS)
    : > "$CALLS"
    cat > "$BIN/ssh" <<EOF
#!/bin/bash
# Fake ssh: record the arguments, skip the options and the host, run the command here.
echo "\$*" >> "$CALLS"
[ ! -e "$TREE/ssh-down" ] || exit 255
while [ \$# -gt 0 ]; do
    case \$1 in
        -o|-i|-p) shift 2 ;;
        -*) shift ;;
        *) break ;;
    esac
done
shift
exec bash -c "\$*"
EOF
    chmod 755 "$BIN/ssh"
}

# Run deploy.sh of the case with the fake ssh first in the PATH.
run_deploy() {
    PATH="$BIN:$PATH" bash "$TREE/deploy.sh" "$@" > "$TREE/output" 2>&1
    STATUS=$?
}

# Tell whether deploy.sh succeeded.
succeeded() { [ "$STATUS" -eq 0 ]; }

# Tell whether deploy.sh stopped with status 1 and an error naming the given text.
failed_with() { [ "$STATUS" -eq 1 ] && grep -q "ERROR: .*$1" "$TREE/output"; }

# Tell whether ssh was never called.
ssh_untouched() { [ ! -s "$CALLS" ]; }

# Tell whether the path has the given octal mode and belongs to root.
root_with_mode() { [ "$(stat -c '%a %U' "$1" 2>/dev/null)" = "$2 root" ]; }

# Tell whether every script is on the NAS, executable.
scripts_deployed() {
    local script
    for script in $SCRIPTS; do
        root_with_mode "$BASE/$script" 755 || return 1
    done
}

# Tell whether the units and nginx rules on the NAS are exactly the ones of the platform and of the features.
units_and_rules_deployed() {
    local kind
    for kind in units nginx; do
        mkdir -p "$TREE/expected/$kind"
        cp "$TREE"/platform/nas/$kind/* "$TREE"/features/*/nas/$kind/* "$TREE/expected/$kind/" || return 1
        diff -r "$TREE/expected/$kind" "$BASE/$kind" > /dev/null || return 1
    done
}

# Tell whether the manifest on the NAS lists exactly the files of the kit copied there: everything but
# the settings of the NAS and its kernel modules, which belong to no release.
manifest_lists_the_kit() {
    local copied
    copied=$(cd "$BASE" && find . -type f ! -name settings.env ! -path './modules/*' | sed 's#^\./##' | LC_ALL=C sort)
    [ -n "$copied" ] && [ "$copied" = "$(cat "$BASE/ui/MANIFEST")" ]
}

# Tell whether the modules on the NAS match their checksums and come from this case.
modules_deployed() { (cd "$BASE/modules/$KERNEL" && sha256sum --quiet -c SHA256SUMS) && grep -q "$TREE" "$BASE/modules/$KERNEL/target_core_mod.ko"; }

[ "$(id -u)" -eq 0 ] || { echo "run as root, in a container (see the header)"; exit 2; }
[ ! -e "$BASE" ] || { echo "$BASE already exists: run in a disposable container (see the header)"; exit 2; }

echo "== no NAS address"
new_case
run_deploy
check "stops, gives the usage" failed_with "usage: ./deploy.sh"
check "ssh never called" ssh_untouched

echo "== settings not filled in"
new_case
mv "$TREE/platform/nas/settings.env" "$TREE/settings.moved"
run_deploy root@nas
check "stops, names settings.env.example" failed_with "settings.env.example"
check "ssh never called" ssh_untouched

echo "== service binary not built"
new_case
mv "$TREE/out/ui/unas-kitd" "$TREE/binary.moved"
run_deploy root@nas
check "stops, names the binary" failed_with "out/ui/unas-kitd"
check "ssh never called" ssh_untouched

echo "== interface override not built"
for piece in unas-kit-override.js unas-kit-override.js.sha256; do
    new_case
    mv "$TREE/out/ui/$piece" "$TREE/override.moved"
    run_deploy root@nas
    check "$piece: stops, names the file and the build" failed_with "out/ui/$piece; build the interface override first: node platform/ui/build.js"
    check "$piece: ssh never called" ssh_untouched
done

echo "== NAS unreachable"
new_case
touch "$TREE/ssh-down"
run_deploy root@nas
check "stops, says SSH failed" failed_with "cannot run a command on root@nas"
check "nothing copied" test ! -e "$BASE"

echo "== modules built for another kernel"
new_case
mv "$TREE/out/modules/$KERNEL" "$TREE/out/modules/0.0.0-other"
run_deploy root@nas
check "stops, names the kernel of the NAS" failed_with "($KERNEL)"
check "nothing copied" test ! -e "$BASE"

echo "== the same file in two features"
new_case
cp "$TREE/features/s3/nas/units/unas-s3.service" "$TREE/features/iscsi/nas/units/"
run_deploy root@nas
check "stops, names the file" failed_with "same file is in two nas directories.*units/unas-s3.service"
check "ssh never called" ssh_untouched

echo "== a unit and a rule that no script installs"
new_case
mkdir -p "$TREE/features/draft/nas/units" "$TREE/features/draft/nas/nginx"
touch "$TREE/features/draft/nas/units/unas-draft.service" "$TREE/features/draft/nas/nginx/shared-runnable-draft.conf"
run_deploy root@nas
check "exit status 0" succeeded
check "the unit is not copied" test ! -e "$BASE/units/unas-draft.service"
check "the rule is not copied" test ! -e "$BASE/nginx/shared-runnable-draft.conf"
check "says which unit was left out" grep -q "not copied: features/draft/nas/units/unas-draft.service" "$TREE/output"
check "says which rule was left out" grep -q "not copied: features/draft/nas/nginx/shared-runnable-draft.conf" "$TREE/output"
check "the units of the kit are still copied" test -r "$BASE/units/unas-kitd.service"
check "the rules of the kit are still copied" test -r "$BASE/nginx/shared-runnable-iscsi-csi.conf"

echo "== first copy, with SSH options"
new_case
mkdir "$TREE/features/iscsi/nas/ui/__pycache__" && touch "$TREE/features/iscsi/nas/ui/__pycache__/lio_apply.pyc"
run_deploy root@nas -i /keys/unas -p 2222
check "exit status 0" succeeded
check "SSH options passed on, before the address" grep -q -- "-i /keys/unas -p 2222 root@nas " "$CALLS"
check "directory reserved to root" root_with_mode "$BASE" 700
check "nine scripts, executable, owned by root" scripts_deployed
check "binary of the Secrets API not copied: it was not built" test ! -e "$BASE/ui/unas-secretsd"
check "settings readable by root only" root_with_mode "$BASE/settings.env" 600
check "settings are the ones of the repository" cmp -s "$TREE/platform/nas/settings.env" "$BASE/settings.env"
check "units and nginx rules copied" units_and_rules_deployed
check "service binary executable" root_with_mode "$BASE/ui/unas-kitd" 755
check "interface override copied with its mark" bash -c "cmp -s '$TREE/out/ui/unas-kit-override.js' '$BASE/ui/unas-kit-override.js' && cd '$BASE/ui' && sha256sum --quiet -c unas-kit-override.js.sha256"
check "LIO helper copied" cmp -s "$TREE/features/iscsi/nas/ui/lio_apply.py" "$BASE/ui/lio_apply.py"
check "Python cache not copied" test ! -e "$BASE/ui/__pycache__"
check "modules copied, checksums match" modules_deployed
check "settings example not copied" test ! -e "$BASE/settings.env.example"
check "the manifest lists every file of the kit copied, and nothing else" manifest_lists_the_kit
check "the manifest names itself" grep -qx "ui/MANIFEST" "$BASE/ui/MANIFEST"
check "the manifest names neither the settings nor a module" bash -c "! grep -qE 'settings\.env|modules/|\.ko\$' '$BASE/ui/MANIFEST'"
check "helper tests not copied" test ! -e "$BASE/ui/test_lio_apply.py"
check "says what to run next" grep -q "create-lun-storage.sh (first install only), then bash $BASE/install.sh" "$TREE/output"

echo "== the binary of the Secrets API was built"
new_case
printf '#!/bin/sh\n' > "$TREE/out/ui/unas-secretsd"
chmod 755 "$TREE/out/ui/unas-secretsd"
run_deploy root@nas
check "exit status 0" succeeded
check "binary of the Secrets API copied, executable" root_with_mode "$BASE/ui/unas-secretsd" 755
check "it is the one that was built" cmp -s "$TREE/out/ui/unas-secretsd" "$BASE/ui/unas-secretsd"
check "the manifest lists it" grep -qx "ui/unas-secretsd" "$BASE/ui/MANIFEST"
check "the manifest lists every file of the kit copied, and nothing else" manifest_lists_the_kit

echo "== a module damaged on the way"
new_case
echo "truncated" > "$TREE/out/modules/$KERNEL/iscsi_target_mod.ko"
run_deploy root@nas
check "stops, says the files do not match" failed_with "do not match"

echo "== copy again over an installation whose service is running"
new_case
echo "saved targets" > "$BASE/saveconfig.json"
cp /bin/sleep "$BASE/ui/unas-kitd"
"$BASE/ui/unas-kitd" 300 &
RUNNING=$!
run_deploy root@nas
check "exit status 0" succeeded
check "modules replaced, checksums match" modules_deployed
check "binary of the running service replaced" cmp -s "$TREE/out/ui/unas-kitd" "$BASE/ui/unas-kitd"
check "the running service was not stopped" kill -0 "$RUNNING"
check "saved target configuration kept" grep -q "saved targets" "$BASE/saveconfig.json"
kill "$RUNNING"

echo "failures: $failures"
[ "$failures" -eq 0 ]
