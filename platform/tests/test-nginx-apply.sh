#!/bin/bash
# Test nginx-apply.sh against a fake nginx, a fake systemctl and a fake Drive. Each case runs a copy of
# the script pointed at its own temporary directories: nothing is written outside them.
# Usage (the script under test requires root and python3, and the interface override is built with node, so
# run it in the image of the nginx suites):
#   docker build -q -t unas-nginx-test -f platform/tests/nginx.Dockerfile platform/tests
#   docker run --rm -v "$PWD:/repo:ro" unas-nginx-test bash /repo/platform/tests/test-nginx-apply.sh
set -uo pipefail

REPO=$(cd "$(dirname "$0")/../.." && pwd)
NAS=$REPO/platform/nas
SCREENS="shared-runnable-iscsi-flag.conf shared-runnable-iscsi-api.conf shared-runnable-iscsi-logs.conf"
EXTENSION_RULE=shared-runnable-kit-override.conf
OVERRIDE=unas-kit-override.js
EXTENSION="$EXTENSION_RULE $OVERRIDE"
CHUNKS='WEBPACK_CHUNK_DRIVE_@ubnt/unifi-drive-ui@9.9.9'
KUBERNETES=shared-runnable-iscsi-csi.conf
SECRETS=shared-runnable-secrets-api.conf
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

# Tell whether every named file is in the include directory of nginx.
installed() {
    local name
    for name in "$@"; do
        [ -e "$DEST/$name" ] || return 1
    done
}

# Tell whether none of the named files is in the include directory of nginx.
absent() {
    local name
    for name in "$@"; do
        [ ! -e "$DEST/$name" ] || return 1
    done
}

# Tell whether every named file was kept aside after a refusal.
kept_aside() {
    local name
    for name in "$@"; do
        [ -e "$BASE/rejected/$name" ] || return 1
    done
}

# Tell whether no file of the kit is in the include directory of nginx.
nothing_installed() { [ -z "$(find "$DEST" -name '*iscsi*' -o -name '*kit-override*')" ]; }

# Tell whether the state file holds exactly this line.
state() { grep -qxF -- "$1" "$STATE" 2>/dev/null; }

# Tell whether the state file holds a line that starts with this text.
state_starts() { grep -qF -- "$1" <(grep -- "^$1" "$STATE" 2>/dev/null); }

# Tell whether the extension rule is written for this script of Drive, and for no other.
rule_names() {
    grep -qxF "location = /app-assets/drive/$1 {" "$DEST/$EXTENSION_RULE" \
        && grep -qxF "    alias /usr/share/unifi-drive/ui/$1;" "$DEST/$EXTENSION_RULE" \
        && [ "$(grep -c 'app-assets/drive/' "$DEST/$EXTENSION_RULE")" -eq 1 ] \
        && ! grep -q '@DRIVE_SCRIPT@' "$DEST/$EXTENSION_RULE"
}

# Tell whether the fake nginx was asked to reload.
reloaded() { grep -qx -- "-s reload" "$CALLS" 2>/dev/null; }

# Tell whether the fake nginx was never asked to reload.
not_reloaded() { ! reloaded; }

# Tell whether the fake nginx was never called at all.
nginx_untouched() { [ ! -s "$CALLS" ]; }

# Tell whether the output of the script under test holds this text.
said() { grep -qF -- "$1" "$ROOT/run.log"; }

# Make the fake Drive ship this main script: its manifest names it and the file is there, with the
# list where webpack registers its chunks.
drive_ships() {
    printf '{"version":"9.9.9","manifest":{"ui":{"dir":"./ui","index":"%s","portal":"index.html"}}}' "$1" > "$DRIVE/config/config.json"
    echo "self[\"$CHUNKS\"]=self[\"$CHUNKS\"]||[];self[\"$CHUNKS\"].push([]);" > "$DRIVE/ui/$1"
}

# Tell whether the override in nginx is the built one, written for the chunk list of this Drive.
override_names_chunks() {
    sed "s|@DRIVE_CHUNKS@|$CHUNKS|g" "$BUILT/$OVERRIDE" | cmp -s - "$DEST/$OVERRIDE" \
        && grep -qF "var CHUNKS = \"$CHUNKS\";" "$DEST/$OVERRIDE"
}

# Mark the include directory as left alone by unifi-core for one minute.
quiet() { touch -d "1 minute ago" "$DEST"; }

# Start a case: an include directory as unifi-core leaves it, a Drive that ships swai-9.9.9.js, a
# service without the volume API, and a fake nginx that has the addition module, records its
# arguments and refuses "-t" for the group of rules the case names.
new_case() {
    ROOT=$(mktemp -d)
    BASE=$ROOT/base
    DEST=$ROOT/http
    DRIVE=$ROOT/drive
    STATE=$ROOT/run/nginx.state
    CALLS=$ROOT/nginx.calls
    mkdir -p "$BASE/nginx" "$BASE/ui" "$DEST" "$ROOT/bin" "$ROOT/run" "$DRIVE/config" "$DRIVE/ui"
    cp "$NAS"/nginx/* "$REPO"/features/*/nas/nginx/* "$BASE/nginx/"
    cp "$BUILT/$OVERRIDE" "$BUILT/$OVERRIDE.sha256" "$BASE/ui/"
    echo "location /proxy/drive/ {}" > "$DEST/shared-runnable-drive.conf"
    echo "upstream drive_api_backend {}" > "$DEST/upstream-drive_api_backend.conf"
    quiet
    drive_ships swai-9.9.9.js
    cat > "$ROOT/bin/nginx" <<FAKE
#!/bin/bash
echo "\$*" >> "$CALLS"
case \$1 in
    -V)
        if [ -e "$ROOT/no-addition" ]; then
            echo "configure arguments: --with-http_sub_module" >&2
        else
            echo "configure arguments: --with-http_addition_module --with-http_sub_module" >&2
        fi
        ;;
    -t)
        [ ! -e "$ROOT/broken" ] || exit 1
        [ ! -e "$ROOT/rejects-screens" ] || [ ! -e "$DEST/shared-runnable-iscsi-flag.conf" ] || exit 1
        [ ! -e "$ROOT/rejects-extension" ] || [ ! -e "$DEST/$EXTENSION_RULE" ] || exit 1
        [ ! -e "$ROOT/rejects-kubernetes" ] || [ ! -e "$DEST/shared-runnable-iscsi-csi.conf" ] || exit 1
        [ ! -e "$ROOT/rejects-secrets" ] || [ ! -e "$DEST/shared-runnable-secrets-api.conf" ] || exit 1
        ;;
esac
exit 0
FAKE
    cat > "$ROOT/bin/systemctl" <<FAKE
#!/bin/bash
[ ! -e "$ROOT/systemctl-fails" ] || exit 1
if [ -e "$ROOT/volume-api" ]; then
    echo "{ path=/persistent/unas-kit/ui/unas-kitd ; argv[]=/persistent/unas-kit/ui/unas-kitd -listen 127.0.0.1:16090 -csi-listen 127.0.0.1:16091 ; }"
else
    echo "{ path=/persistent/unas-kit/ui/unas-kitd ; argv[]=/persistent/unas-kit/ui/unas-kitd -listen 127.0.0.1:16090 ; }"
fi
FAKE
    chmod 755 "$ROOT/bin/nginx" "$ROOT/bin/systemctl"
}

# Run the script on the directories of the current case, with optional NAME=VALUE constants changed.
run() {
    local expr pair
    expr="s|^BASE=.*|BASE=$BASE|;s|^DEST=.*|DEST=$DEST|;s|^STATE=.*|STATE=$STATE|"
    expr="$expr;s|^MANIFEST=.*|MANIFEST=$DRIVE/config/config.json|;s|^DRIVE_UI=.*|DRIVE_UI=$DRIVE/ui|"
    # The Secrets API counts as installed once the case has created this file.
    expr="$expr;s|^SECRETS_UNIT=.*|SECRETS_UNIT=$ROOT/unas-secretsd.service|"
    for pair in "$@"; do
        expr="$expr;s|^${pair%%=*}=.*|$pair|"
    done
    sed "$expr" "$NAS/nginx-apply.sh" > "$ROOT/apply.sh"
    PATH="$ROOT/bin:$PATH" bash "$ROOT/apply.sh" >"$ROOT/run.log" 2>&1
}

[ "$(id -u)" -eq 0 ] || { echo "ERROR: nginx-apply.sh requires root; run this test in a container (see Usage)" >&2; exit 1; }
[ -r "$NAS/nginx-apply.sh" ] || { echo "ERROR: $NAS/nginx-apply.sh not found" >&2; exit 1; }
# The interface override as deploy.sh sends it: built once, with its mark.
BUILT=$(mktemp -d)
node "$REPO/platform/ui/build.js" "$BUILT" > "$BUILT/build.log" 2>&1 || { echo "ERROR: platform/ui/build.js does not build the override: $(cat "$BUILT/build.log")" >&2; exit 1; }

echo "== every group accepted, volume API off"
new_case
run
check "exit 0" [ $? -eq 0 ]
# shellcheck disable=SC2086
check "screens and extension installed" installed $SCREENS $EXTENSION
check "Kubernetes rule not installed" absent "$KUBERNETES"
check "extension rule written for the script of the manifest" rule_names swai-9.9.9.js
check "override written for the chunk list of this Drive" override_names_chunks
check "nginx reloaded" reloaded
check "state: screens active" state "screens active"
check "state: extension active, with the script" state "extension active swai-9.9.9.js"
check "state: kubernetes off" state "kubernetes off"
check "Secrets rule not installed" absent "$SECRETS"
check "state: secrets off" state "secrets off"
check "state: one line per group" [ "$(wc -l < "$STATE")" -eq 4 ]
check "nothing kept aside" [ ! -e "$BASE/rejected" ]

echo "== Secrets API installed"
new_case
touch "$ROOT/unas-secretsd.service"
run
check "exit 0" [ $? -eq 0 ]
# shellcheck disable=SC2086
check "screens, extension and Secrets rule installed" installed $SCREENS $EXTENSION "$SECRETS"
check "Secrets rule is the one of the repository" cmp -s "$REPO/features/secrets/nas/nginx/$SECRETS" "$DEST/$SECRETS"
check "state: secrets active" state "secrets active"

echo "== Secrets API removed after a run that published its rule"
rm "$ROOT/unas-secretsd.service"
: > "$CALLS"
run
check "exit 0" [ $? -eq 0 ]
check "Secrets rule withdrawn" absent "$SECRETS"
check "state: secrets off" state "secrets off"

echo "== nginx refuses the Secrets rule only"
new_case
touch "$ROOT/unas-secretsd.service" "$ROOT/rejects-secrets"
run
check "exit 1" [ $? -eq 1 ]
# shellcheck disable=SC2086
check "screens and extension stay" installed $SCREENS $EXTENSION
check "Secrets rule taken out" absent "$SECRETS"
check "Secrets rule kept aside" kept_aside "$SECRETS"
check "nginx reloaded" reloaded
check "state: secrets refused" state_starts "secrets refused"

echo "== volume API on"
new_case
touch "$ROOT/volume-api"
run
check "exit 0" [ $? -eq 0 ]
# shellcheck disable=SC2086
check "three groups installed" installed $SCREENS $EXTENSION "$KUBERNETES"
check "state: kubernetes active" state "kubernetes active"

echo "== nginx refuses the extension only"
new_case
touch "$ROOT/volume-api" "$ROOT/rejects-extension"
run
check "exit 1" [ $? -eq 1 ]
# shellcheck disable=SC2086
check "screens stay" installed $SCREENS
check "Kubernetes rule stays" installed "$KUBERNETES"
# shellcheck disable=SC2086
check "extension taken out, override included" absent $EXTENSION
# shellcheck disable=SC2086
check "extension kept aside" kept_aside $EXTENSION
check "nginx reloaded with the other groups" reloaded
check "state: screens active" state "screens active"
check "state: extension refused" state_starts "extension refused"
check "state: kubernetes active" state "kubernetes active"
check "names the state file" said "see $STATE"

echo "== nginx refuses the screens"
new_case
touch "$ROOT/volume-api" "$ROOT/rejects-screens"
run
check "exit 1" [ $? -eq 1 ]
# shellcheck disable=SC2086
check "screens taken out" absent $SCREENS
# shellcheck disable=SC2086
check "screens kept aside" kept_aside $SCREENS
# shellcheck disable=SC2086
check "extension not installed: it needs the screens" absent $EXTENSION
check "Kubernetes rule stays" installed "$KUBERNETES"
check "nginx reloaded" reloaded
check "state: screens refused" state_starts "screens refused"
check "state: extension skipped" state_starts "extension skipped"
check "state: kubernetes active" state "kubernetes active"
check "Drive rules untouched" [ -s "$DEST/shared-runnable-drive.conf" ]

echo "== nginx refuses the Kubernetes rule only"
new_case
touch "$ROOT/volume-api" "$ROOT/rejects-kubernetes"
run
check "exit 1" [ $? -eq 1 ]
# shellcheck disable=SC2086
check "screens and extension stay" installed $SCREENS $EXTENSION
check "Kubernetes rule taken out" absent "$KUBERNETES"
check "Kubernetes rule kept aside" kept_aside "$KUBERNETES"
check "nginx reloaded" reloaded
check "state: kubernetes refused" state_starts "kubernetes refused"

echo "== nginx already invalid without the kit"
new_case
touch "$ROOT/broken"
echo "screens active" > "$STATE"
run
check "exit 1" [ $? -eq 1 ]
check "nothing installed" nothing_installed
check "nginx not reloaded" not_reloaded
check "said so" said "even without the rules of the kit"
check "state of the earlier run removed" [ ! -e "$STATE" ]

echo "== manifest of Drive missing"
new_case
mv "$DRIVE/config/config.json" "$ROOT/manifest.moved"
run
check "exit 1" [ $? -eq 1 ]
# shellcheck disable=SC2086
check "screens stay" installed $SCREENS
# shellcheck disable=SC2086
check "extension not installed" absent $EXTENSION
check "nginx reloaded" reloaded
check "state: screens active" state "screens active"
check "state: extension failed, names the manifest" state_starts "extension failed cannot read the name of the main script of Drive (manifest.ui.index) in $DRIVE/config/config.json"

echo "== manifest of Drive without the name of its script"
new_case
echo '{"manifest":{"ui":{"dir":"./ui"}}}' > "$DRIVE/config/config.json"
run
check "exit 1" [ $? -eq 1 ]
# shellcheck disable=SC2086
check "screens stay" installed $SCREENS
# shellcheck disable=SC2086
check "extension not installed" absent $EXTENSION
check "state: extension failed" state_starts "extension failed cannot read"

echo "== manifest of Drive that does not hold JSON"
new_case
echo 'not json' > "$DRIVE/config/config.json"
run
check "exit 1" [ $? -eq 1 ]
# shellcheck disable=SC2086
check "screens stay" installed $SCREENS
check "state: extension failed" state_starts "extension failed cannot read"

echo "== manifest of Drive names something that is not a file name"
for name in "../evil.js" "swai.js; }" "swai 1.js" "swai-1.css" "sub/swai.js"; do
    new_case
    mkdir -p "$DRIVE/ui/sub"
    echo "console.log('evil')" > "$DRIVE/evil.js"
    printf '{"manifest":{"ui":{"index":"%s"}}}' "$name" > "$DRIVE/config/config.json"
    echo "x" > "$DRIVE/ui/$name" 2>/dev/null
    run
    check "'$name': exit 1" [ $? -eq 1 ]
    # shellcheck disable=SC2086
    check "'$name': extension not installed" absent $EXTENSION
    # shellcheck disable=SC2086
    check "'$name': screens stay" installed $SCREENS
    check "'$name': state says the manifest gives no script file name" state_starts "extension failed $DRIVE/config/config.json does not give a script file name"
done

echo "== nginx without the addition module"
new_case
touch "$ROOT/no-addition"
run
check "exit 1" [ $? -eq 1 ]
# shellcheck disable=SC2086
check "screens stay" installed $SCREENS
# shellcheck disable=SC2086
check "extension not installed" absent $EXTENSION
check "nginx reloaded" reloaded
check "state: names the module" state "extension failed this nginx has no addition module (--with-http_addition_module)"

echo "== override changed after its build"
new_case
echo '// changed by hand' >> "$BASE/ui/$OVERRIDE"
run
check "exit 1" [ $? -eq 1 ]
# shellcheck disable=SC2086
check "screens stay" installed $SCREENS
# shellcheck disable=SC2086
check "extension not installed" absent $EXTENSION
check "nginx reloaded" reloaded
check "state: says the script is not the built one" state_starts "extension failed $BASE/ui/$OVERRIDE is not the script platform/ui/build.js made"

echo "== main script of Drive names no chunk list"
new_case
echo "window.drive = true;" > "$DRIVE/ui/swai-9.9.9.js"
run
check "exit 1" [ $? -eq 1 ]
# shellcheck disable=SC2086
check "screens stay" installed $SCREENS
# shellcheck disable=SC2086
check "extension not installed" absent $EXTENSION
check "state: says this Drive is not supported" state_starts "extension failed swai-9.9.9.js names no webpack chunk list"

echo "== main script of Drive names several chunk lists"
new_case
echo "self[\"$CHUNKS\"]=[];self[\"WEBPACK_CHUNK_DRIVE_other\"]=[];" > "$DRIVE/ui/swai-9.9.9.js"
run
check "exit 1" [ $? -eq 1 ]
# shellcheck disable=SC2086
check "extension not installed" absent $EXTENSION
check "state: says this Drive is not supported" state_starts "extension failed swai-9.9.9.js names several webpack chunk lists"

echo "== script named by the manifest is not there"
new_case
mv "$DRIVE/ui/swai-9.9.9.js" "$ROOT/script.moved"
started=$(date +%s)
run SCRIPT_WAIT_SECONDS=3
code=$?
check "exit 1" [ "$code" -eq 1 ]
check "waited for it" [ $(( $(date +%s) - started )) -ge 3 ]
# shellcheck disable=SC2086
check "screens stay" installed $SCREENS
# shellcheck disable=SC2086
check "extension not installed" absent $EXTENSION
check "state: names the script and its directory" state "extension failed $DRIVE/config/config.json names swai-9.9.9.js, which is not in $DRIVE/ui"

echo "== script named by the manifest arrives while Drive is being updated"
new_case
mv "$DRIVE/ui/swai-9.9.9.js" "$ROOT/script.moved"
( sleep 3; cp "$ROOT/script.moved" "$DRIVE/ui/swai-9.9.9.js" ) &
run SCRIPT_WAIT_SECONDS=30
check "exit 0" [ $? -eq 0 ]
wait
# shellcheck disable=SC2086
check "extension installed" installed $EXTENSION
check "state: extension active" state "extension active swai-9.9.9.js"

echo "== an update of Drive renames its script"
new_case
run
check "first run: exit 0" [ $? -eq 0 ]
check "first run: rule for the first name" rule_names swai-9.9.9.js
drive_ships swai-10.0.0.js
quiet
: > "$CALLS"
run
check "second run: exit 0" [ $? -eq 0 ]
check "second run: rule for the new name only" rule_names swai-10.0.0.js
check "second run: nginx reloaded" reloaded
check "second run: state names the new script" state "extension active swai-10.0.0.js"
check "second run: state has one line per group" [ "$(wc -l < "$STATE")" -eq 4 ]

echo "== volume API switched off after a run"
new_case
touch "$ROOT/volume-api"
run
check "first run: Kubernetes rule installed" installed "$KUBERNETES"
mv "$ROOT/volume-api" "$ROOT/volume-api.off"
quiet
run
check "second run: exit 0" [ $? -eq 0 ]
check "second run: Kubernetes rule gone" absent "$KUBERNETES"
check "second run: state: kubernetes off" state "kubernetes off"

echo "== command of the service cannot be read"
new_case
touch "$ROOT/systemctl-fails"
run
check "exit 1" [ $? -eq 1 ]
# shellcheck disable=SC2086
check "screens and extension stay" installed $SCREENS $EXTENSION
check "Kubernetes rule not installed" absent "$KUBERNETES"
check "state: kubernetes failed" state "kubernetes failed cannot read the command of unas-kitd.service"

echo "== Drive rules missing"
new_case
mv "$DEST/upstream-drive_api_backend.conf" "$ROOT/"
quiet
run WAIT_SECONDS=3
check "exit 1" [ $? -eq 1 ]
check "nothing installed" nothing_installed
check "nginx never called" nginx_untouched
check "no state written" [ ! -e "$STATE" ]

echo "== include directory still changing"
new_case
touch "$DEST"
started=$(date +%s)
run SETTLE_SECONDS=4
code=$?
check "exit 0 once quiet" [ "$code" -eq 0 ]
check "waited" [ $(( $(date +%s) - started )) -ge 3 ]
# shellcheck disable=SC2086
check "installed" installed $SCREENS $EXTENSION

echo "== one file missing from the base directory"
for name in $SCREENS "nginx/$EXTENSION_RULE" "nginx/$KUBERNETES" "ui/$OVERRIDE" "ui/$OVERRIDE.sha256"; do
    case $name in */*) ;; *) name=nginx/$name ;; esac
    new_case
    mv "$BASE/$name" "$ROOT/moved"
    run
    check "$name: exit 1" [ $? -eq 1 ]
    check "$name: named" said "missing $BASE/$name"
    check "$name: nginx never called" nginx_untouched
    check "$name: nothing installed" nothing_installed
done

echo "failures: $failures"
[ "$failures" -eq 0 ]
