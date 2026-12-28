#!/bin/bash
# Put the rules of the kit back into the nginx include directory of UniFi OS, then reload nginx.
# nginx.service empties that directory each time it starts, and unifi-core writes its own rules again.
# The rules go in by group, each one checked by nginx on its own: a group that nginx refuses is taken
# out alone and the others stay. The outcome of each group is written to STATE.
# Run by unas-kit-nginx.service after every nginx start and after an update of Drive. Safe to run again.
set -euo pipefail

BASE=/persistent/unas-kit
SRC=$BASE/nginx
# Where deploy.sh puts what platform/ui/build.js made: the override script and its mark.
UI=$BASE/ui
DEST=/data/unifi-core/config/http
REJECTED=$BASE/rejected
# One line per group: its name, its state (active, off, refused, failed or skipped), then a detail.
STATE=/run/unas-kit-nginx.state
# Drive names its main script in its manifest: the extension rule is written for that name.
MANIFEST=/usr/share/unifi-drive/config/config.json
DRIVE_UI=/usr/share/unifi-drive/ui
SERVICE=unas-kitd.service
SCREENS_RULES="shared-runnable-iscsi-flag.conf shared-runnable-iscsi-api.conf shared-runnable-iscsi-logs.conf"
EXTENSION_RULE=shared-runnable-kit-override.conf
# The script platform/ui/build.js made. Copied next to the rules: the nginx workers serve it, and they cannot read BASE.
EXTENSION_OVERRIDE=unas-kit-override.js
# The mark platform/ui/build.js gave the script once it had checked it.
EXTENSION_MARK=$EXTENSION_OVERRIDE.sha256
KUBERNETES_RULE=shared-runnable-iscsi-csi.conf
SECRETS_RULE=shared-runnable-secrets-api.conf
# The unit secrets-install.sh installs: the rule of the Secrets API is published only with it.
SECRETS_UNIT=/etc/systemd/system/unas-secretsd.service
# Our rules proxy to the Drive upstream: they are only valid once unifi-core has written these.
NEEDED="shared-runnable-drive.conf upstream-drive_api_backend.conf"
WAIT_SECONDS=300
SETTLE_SECONDS=10
# An update of Drive replaces its files one by one: its manifest can name a script that is not there yet.
SCRIPT_WAIT_SECONDS=20

report=""
problems=no
nginx_checked=no
drive_script=""
chunk_list=""
extension_problem=""

# Print an informational line to the journal.
log() { echo "unas-kit: $*"; }

# Print an error with its remediation and stop.
fail() { echo "unas-kit: ERROR: $*" >&2; exit 1; }

# Tell whether unifi-core has finished writing: the Drive rules exist and the directory is quiet.
drive_rules_ready() {
    local name
    for name in $NEEDED; do
        [ -s "$DEST/$name" ] || return 1
    done
    [ $(( $(date +%s) - $(stat -c %Y "$DEST") )) -ge "$SETTLE_SECONDS" ]
}

# Note the outcome of one group, for the journal and for the state file.
record() {
    local group=$1 state=$2 detail=${3:-}
    report="$report$group $state${detail:+ $detail}"$'\n'
    case $state in
        refused|failed)
            problems=yes
            echo "unas-kit: ERROR: $group rules $state${detail:+: $detail}" >&2
            ;;
        *) log "$group rules $state${detail:+: $detail}" ;;
    esac
}

# Ask nginx whether it accepts its configuration with the files just added, and take them out if not.
# A configuration nginx refuses must never stay in place: its next reload would fail for the whole UniFi OS UI.
accepted() {
    local name
    if nginx -t; then
        nginx_checked=yes
        return 0
    fi
    mkdir -p "$REJECTED"
    for name in "$@"; do
        mv "$DEST/$name" "$REJECTED/$name"
    done
    # Until nginx has accepted its configuration once, the refusal may come from a file that is not ours.
    if [ "$nginx_checked" = no ]; then
        nginx -t || fail "nginx configuration is invalid even without the rules of the kit; none is installed, check nginx -t"
        nginx_checked=yes
    fi
    return 1
}

# Print the file name of the main script of Drive, as the manifest of Drive gives it.
read_drive_script() {
    python3 -I -c 'import json, sys
print(json.load(open(sys.argv[1], encoding="utf-8"))["manifest"]["ui"]["index"])' "$MANIFEST"
}

# Print the name of the list where webpack registers the chunks of Drive, as the main script of Drive writes it.
read_chunk_list() { grep -o 'WEBPACK_CHUNK_DRIVE_[A-Za-z0-9@/._-]*' "$DRIVE_UI/$1" | sort -u; }

# Find what the extension rule needs, before any file of nginx is touched: an override script that is
# the one platform/ui/build.js made, the addition module of nginx, the main script of Drive and its chunk list.
# Sets drive_script and chunk_list, or extension_problem when the extension cannot be installed.
prepare_extension() {
    local deadline
    # The script is appended to the script of Drive: one that is cut short or changed by hand, and so
    # was never checked, could keep Drive itself from loading.
    if ! (cd "$UI" && sha256sum --status -c "$EXTENSION_MARK"); then
        extension_problem="$UI/$EXTENSION_OVERRIDE is not the script platform/ui/build.js made; build it and run deploy.sh again"
        return 0
    fi
    if [[ "$(nginx -V 2>&1)" != *http_addition_module* ]]; then
        extension_problem="this nginx has no addition module (--with-http_addition_module)"
        return 0
    fi
    if ! drive_script=$(read_drive_script); then
        extension_problem="cannot read the name of the main script of Drive (manifest.ui.index) in $MANIFEST"
        return 0
    fi
    # The name goes into an nginx rule: nothing but a plain file name is accepted.
    if [[ ! "$drive_script" =~ ^[A-Za-z0-9._-]+\.js$ ]]; then
        extension_problem="$MANIFEST does not give a script file name in manifest.ui.index"
        return 0
    fi
    deadline=$(( $(date +%s) + SCRIPT_WAIT_SECONDS ))
    until [ -r "$DRIVE_UI/$drive_script" ]; do
        if [ "$(date +%s)" -ge "$deadline" ]; then
            extension_problem="$MANIFEST names $drive_script, which is not in $DRIVE_UI"
            return 0
        fi
        sleep 2
    done
    if ! chunk_list=$(read_chunk_list "$drive_script"); then
        extension_problem="$drive_script names no webpack chunk list (WEBPACK_CHUNK_DRIVE_...); this version of Drive is not supported"
        return 0
    fi
    # The name goes into a script and into a sed expression: one name, of plain characters only.
    if [[ ! "$chunk_list" =~ ^WEBPACK_CHUNK_DRIVE_[A-Za-z0-9@/._-]+$ ]]; then
        extension_problem="$drive_script names several webpack chunk lists; this version of Drive is not supported"
        return 0
    fi
}

# The iSCSI screens of Drive: the flag that shows them, and the route of their calls to unas-kitd.
apply_screens() {
    local name
    for name in $SCREENS_RULES; do
        install -m 0644 "$SRC/$name" "$DEST/$name"
    done
    # shellcheck disable=SC2086
    if accepted $SCREENS_RULES; then
        record screens active
    else
        record screens refused "moved to $REJECTED"
    fi
}

# The extension of the Drive interface: nginx appends the override script to the main script of Drive.
apply_extension() {
    # The override calls unas-kitd through the route of the iSCSI screens.
    if [ ! -e "$DEST/shared-runnable-iscsi-api.conf" ]; then
        record extension skipped "needs the screens rules"
        return 0
    fi
    if [ -n "$extension_problem" ]; then
        record extension failed "$extension_problem"
        return 0
    fi
    # The rule and the override are templates: the names read in Drive are written into them here.
    sed "s/@DRIVE_SCRIPT@/$drive_script/g" "$SRC/$EXTENSION_RULE" | install -m 0644 /dev/stdin "$DEST/$EXTENSION_RULE"
    sed "s|@DRIVE_CHUNKS@|$chunk_list|g" "$UI/$EXTENSION_OVERRIDE" | install -m 0644 /dev/stdin "$DEST/$EXTENSION_OVERRIDE"
    if accepted "$EXTENSION_RULE" "$EXTENSION_OVERRIDE"; then
        record extension active "$drive_script"
    else
        record extension refused "moved to $REJECTED"
    fi
}

# The volume API for Kubernetes: published only while unas-kitd is set to serve it.
apply_kubernetes() {
    local command
    if ! command=$(systemctl show "$SERVICE" --property ExecStart --value); then
        record kubernetes failed "cannot read the command of $SERVICE"
        return 0
    fi
    if [[ "$command" != *-csi-listen* ]]; then
        record kubernetes off
        return 0
    fi
    install -m 0644 "$SRC/$KUBERNETES_RULE" "$DEST/$KUBERNETES_RULE"
    if accepted "$KUBERNETES_RULE"; then
        record kubernetes active
    else
        record kubernetes refused "moved to $REJECTED"
    fi
}

# The Secrets API of the Secrets page of Drive: published only while its service is installed.
apply_secrets() {
    if [ ! -e "$SECRETS_UNIT" ]; then
        record secrets off
        return 0
    fi
    install -m 0644 "$SRC/$SECRETS_RULE" "$DEST/$SECRETS_RULE"
    if accepted "$SECRETS_RULE"; then
        record secrets active
    else
        record secrets refused "moved to $REJECTED"
    fi
}

[ "$(id -u)" -eq 0 ] || fail "must run as root"
for tool in nginx python3 sha256sum systemctl; do
    command -v "$tool" >/dev/null || fail "$tool not found"
done
for name in $SCREENS_RULES $EXTENSION_RULE $KUBERNETES_RULE $SECRETS_RULE; do
    [ -r "$SRC/$name" ] || fail "missing $SRC/$name; copy the nginx rules again"
done
for name in $EXTENSION_OVERRIDE $EXTENSION_MARK; do
    [ -r "$UI/$name" ] || fail "missing $UI/$name; build the interface override and run deploy.sh again"
done
# The state of an earlier run must not outlive it.
rm -f -- "$STATE"

deadline=$(( $(date +%s) + WAIT_SECONDS ))
until drive_rules_ready; do
    [ "$(date +%s)" -lt "$deadline" ] || fail "the Drive nginx rules did not appear in $DEST within ${WAIT_SECONDS}s; no rule of the kit is installed"
    sleep 2
done
prepare_extension

# Each group is judged on what this run installs: nothing of an earlier run stays in the way.
for name in $SCREENS_RULES $EXTENSION_RULE $EXTENSION_OVERRIDE $KUBERNETES_RULE $SECRETS_RULE; do
    rm -f -- "$DEST/$name"
done
apply_screens
apply_extension
apply_kubernetes
apply_secrets
nginx -s reload
printf '%s' "$report" > "$STATE.new"
mv "$STATE.new" "$STATE"
[ "$problems" = no ] || fail "nginx reloaded without some rules of the kit; see $STATE"
log "rules of the kit installed in $DEST, nginx reloaded"
