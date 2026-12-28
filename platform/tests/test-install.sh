#!/bin/bash
# Test install.sh against fake systemctl, targetctl, mountpoint, findmnt and btrfs. Each case runs a copy of the
# script pointed at its own temporary root: nothing is written outside it.
# Usage (the script under test requires root, so run it in a container):
#   docker run --rm -v "$PWD:/repo:ro" debian:trixie bash /repo/platform/tests/test-install.sh
set -uo pipefail

REPO=$(cd "$(dirname "$0")/../.." && pwd)
NAS=$REPO/platform/nas
UUID=11111111-2222-3333-4444-555555555555
UNITS="unas-iscsi-modules.service mnt-iscsi.mount unas-iscsi-backup.path unas-iscsi-backup.service unas-kitd.service unas-kit-nginx.service unas-kit-drive-watch.path unas-kit-drive-watch.service unas-kit-stop-snapshot.service unas-kit-update.path unas-kit-update.service unas-kit-repair.service"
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

# Start a case: a NAS root holding a complete /persistent/unas-kit, a mounted Drive volume with its
# @iscsi subvolume, fake system commands, and a copy of install.sh that only knows this root.
new_case() {
    ROOT=$(mktemp -d)
    BASE=$ROOT/persistent/unas-kit
    UNITDIR=$ROOT/etc/systemd/system
    RTSLIB=$ROOT/etc/rtslib-fb-target
    CALLS=$ROOT/systemctl.calls
    STATE=$ROOT/state
    BIN=$ROOT/bin
    mkdir -p "$BASE/ui" "$BASE/modules/$(uname -r)" "$UNITDIR" "$STATE" "$BIN"
    # The files deploy.sh gathers from the platform and from the features.
    mkdir -p "$BASE/units" "$BASE/nginx"
    cp "$REPO/features/iscsi/nas/load-modules.sh" "$NAS/nginx-apply.sh" "$NAS/release-key.pub" "$NAS/kit-installed.sh" "$BASE/"
    cp "$NAS"/units/* "$REPO"/features/*/nas/units/* "$BASE/units/"
    cp "$NAS"/nginx/* "$REPO"/features/*/nas/nginx/* "$BASE/nginx/"
    cp "$REPO/features/iscsi/nas/ui/lio_apply.py" "$BASE/ui/"
    # What deploy.sh sends from out/ui: install.sh only checks that the override and its mark are there.
    echo "// override" > "$BASE/ui/unas-kit-override.js"
    echo "mark" > "$BASE/ui/unas-kit-override.js.sha256"
    printf '#!/bin/sh\n' > "$BASE/ui/unas-kitd"
    chmod 755 "$BASE/ui/unas-kitd"
    printf 'POOL_UUID=%s\n' "$UUID" > "$BASE/settings.env"
    # The manifest deploy.sh writes: the files of the kit, not the settings nor the modules.
    touch "$BASE/ui/MANIFEST"
    (cd "$BASE" && find . -type f ! -name settings.env ! -path './modules/*' | sed 's#^\./##' | LC_ALL=C sort) > "$ROOT/manifest"
    cp "$ROOT/manifest" "$BASE/ui/MANIFEST"
    : > "$CALLS"
    touch "$STATE/mounted" "$STATE/iscsi-subvolume"
    # The unit of the nginx rules fails when the case says that nginx refused some of them.
    printf '#!/bin/sh\necho "$*" >> "%s"\n[ "$*" != "restart unas-kit-nginx.service" ] || [ ! -e "%s/rules-refused" ]\n' "$CALLS" "$STATE" > "$BIN/systemctl"
    printf '#!/bin/sh\nexit 0\n' > "$BIN/targetctl"
    printf '#!/bin/sh\n[ -e "%s/mounted" ]\n' "$STATE" > "$BIN/mountpoint"
    echo "$UUID" > "$STATE/fs-uuid"
    printf '#!/bin/sh\ncat "%s/fs-uuid"\n' "$STATE" > "$BIN/findmnt"
    printf '#!/bin/sh\necho "ID 256 gen 10 top level 5 path <FS_TREE>/@unifi"\nif [ -e "%s/iscsi-subvolume" ]; then echo "ID 758 gen 10 top level 5 path <FS_TREE>/@iscsi"; fi\n' "$STATE" > "$BIN/btrfs"
    # dpkg and apt: two LIO packages installed, the first with its file in the cache of apt, the
    # second to download. A package file here is a text file holding its version.
    mkdir -p "$ROOT/var/cache/apt/archives"
    echo "1:2.1.53-1.3" > "$ROOT/var/cache/apt/archives/targetcli-fb_1%3a2.1.53-1.3_all.deb"
    echo "0.9-old" > "$ROOT/var/cache/apt/archives/targetcli-fb_0.9-old_all.deb"
    printf '#!/bin/sh\ncase "$3" in targetcli-fb) printf 1:2.1.53-1.3;; python3-six) printf 1.17.0-1;; *) exit 1;; esac\n' > "$BIN/dpkg-query"
    printf '#!/bin/sh\ncat "$2"\n' > "$BIN/dpkg-deb"
    printf '#!/bin/sh\necho "$*" >> "%s/apt.calls"\n[ ! -e "%s/no-network" ] || exit 100\nname=${3%%%%=*}; echo "${3#*=}" > "${name}_${3#*=}_all.deb"\n' "$ROOT" "$STATE" > "$BIN/apt-get"
    chmod 755 "$BIN"/*
    sed -e "s#/persistent/#$ROOT/persistent/#g" -e "s#/etc/#$ROOT/etc/#g" -e "s#=/var/cache/#=$ROOT/var/cache/#g" \
        -e "s#/mnt/iscsi#$ROOT/mnt/iscsi#g" -e "s#=/volume/#=$ROOT/volume/#g" \
        "$NAS/install.sh" > "$ROOT/install.sh"
}

# Run the copy under test with the fake commands first in the PATH.
run_install() {
    PATH="$BIN:$PATH" bash "$ROOT/install.sh" > "$ROOT/output" 2>&1
    STATUS=$?
}

# Tell whether no command of the copy under test names a system path outside its root.
confined() { ! grep -qE "(^|[ =\"'])/(persistent|etc|mnt|volume|var)(/|\$| )" < <(grep -v '^ *#' "$ROOT/install.sh"); }

# Tell whether the script succeeded.
succeeded() { [ "$STATUS" -eq 0 ]; }

# Tell whether the script stopped with status 1 and an error naming the given text.
failed_with() { [ "$STATUS" -eq 1 ] && grep -q "ERROR: .*$1" "$ROOT/output"; }

# Tell whether systemctl received exactly this command line.
called() { grep -qxF -- "$1" "$CALLS"; }

# Tell whether no systemctl command line matches the expression.
never_called() { ! grep -qE -- "$1" "$CALLS"; }

# Tell whether nothing was installed and systemd was left alone.
nothing_installed() { [ -z "$(ls -A "$UNITDIR")" ] && [ ! -s "$CALLS" ] && [ ! -e "$RTSLIB" ] && [ ! -e "$ROOT/mnt" ]; }

# Tell whether every unit is installed with mode 644.
units_installed() {
    local unit
    for unit in $UNITS; do
        [ "$(stat -c %a "$UNITDIR/$unit" 2>/dev/null)" = 644 ] || return 1
    done
}

# Tell whether no installed unit still holds the template marker.
no_marker_left() { ! grep -rq '@POOL_UUID@' "$UNITDIR"; }

# Tell whether the file has the given octal mode.
has_mode() { [ "$(stat -c %a "$1" 2>/dev/null)" = "$2" ]; }

[ "$(id -u)" -eq 0 ] || { echo "run as root, in a container (see the header)"; exit 2; }
[ -r "$NAS/install.sh" ] || { echo "$NAS/install.sh not found"; exit 2; }

echo "== first install, no saved target configuration"
new_case
check "copy under test writes nowhere outside its root" confined
run_install
check "exit status 0" succeeded
check "every unit installed, mode 644" units_installed
check "no template marker left in the installed units" no_marker_left
check "mount unit asserts the Drive volume of the settings" grep -qx "AssertPathIsMountPoint=/volume/$UUID" "$UNITDIR/mnt-iscsi.mount"
check "mount unit mounts the pool of the settings" grep -qx "What=/dev/disk/by-uuid/$UUID" "$UNITDIR/mnt-iscsi.mount"
check "API service gets the pool identifier" grep -q -- "-pool-id $UUID" "$UNITDIR/unas-kitd.service"
check "drop-in of rtslib-fb-targetctl installed" has_mode "$UNITDIR/rtslib-fb-targetctl.service.d/10-unas-iscsi.conf" 644
check "LUN mount point created" test -d "$ROOT/mnt/iscsi"
check "rtslib directory mode 700" has_mode "$RTSLIB" 700
check "rtslib backup directory mode 700" has_mode "$RTSLIB/backup" 700
check "systemd reloaded" called "daemon-reload"
check "nine units enabled" called "enable unas-iscsi-modules.service unas-iscsi-backup.path unas-kit-drive-watch.path rtslib-fb-targetctl.service unas-kit-stop-snapshot.service unas-kit-update.path unas-kitd.service unas-kit-nginx.service unas-kit-repair.service"
check "modules, the three watches, target restore and the snapshot at a stop started" called "start unas-iscsi-modules.service unas-iscsi-backup.path unas-kit-drive-watch.path rtslib-fb-targetctl.service unas-kit-stop-snapshot.service unas-kit-update.path"
check "the update is left to its watch" never_called "unas-kit-update.service"
check "the repair is left to the boot" never_called "^(start|restart) .*unas-kit-repair.service"
check "the package in the cache of apt is kept, at the version installed" grep -qx "1:2.1.53-1.3" "$BASE/packages/targetcli-fb_1%3a2.1.53-1.3_all.deb"
check "the package absent from the cache is downloaded, at the version installed" grep -qx "download -qq python3-six=1.17.0-1" "$ROOT/apt.calls"
check "two packages kept, not the older file nor a package not installed" test "$(ls "$BASE/packages" | grep -c '\.deb$')" = 2
check "the sums of the packages kept are right" sh -c "cd '$BASE/packages' && sha256sum --quiet -c SHA256SUMS"
check "no work directory left" test -z "$(ls -d "$BASE"/packages.new.* 2>/dev/null)"

echo "== install again without the network: the packages already kept are enough"
: > "$ROOT/apt.calls"
touch "$STATE/no-network"
run_install
check "exit status 0" succeeded
check "nothing downloaded" test ! -s "$ROOT/apt.calls"
check "the two packages are still kept" test "$(ls "$BASE/packages" | grep -c '\.deb$')" = 2

echo "== first install without the network: installed, with a warning"
new_case
touch "$STATE/no-network"
run_install
check "exit status 0" succeeded
check "the warning names the step to redo by hand" grep -q "WARNING: could not keep the packages.*step 7" "$ROOT/output"
check "no half-filled directory of packages" test ! -e "$BASE/packages"
check "no work directory left" test -z "$(ls -d "$BASE"/packages.new.* 2>/dev/null)"
check "the service may write its state, and no longer next to its binary" grep -qx "ReadWritePaths=/persistent/unas-kit/state /mnt/iscsi /sys/kernel/config /etc/rtslib-fb-target" "$UNITDIR/unas-kitd.service"
check "state directory of the service created, mode 700" has_mode "$BASE/state" 700
check "a service with no state to move is not stopped" never_called "^stop "
check "the files of this version are kept as those installed" cmp -s "$BASE/ui/MANIFEST" "$BASE/MANIFEST.installed"
check "the units installed are kept, one a line" test "$(tr '\n' ' ' < "$BASE/installed-units.platform")" = "$UNITS "
check "a first install removes nothing" bash -c "! grep -q 'removed' '$ROOT/output'"
check "nothing is disabled" never_called "^disable"
check "API service restarted" called "restart unas-kitd.service"
check "nginx rules applied last" [ "$(tail -n 1 "$CALLS")" = "restart unas-kit-nginx.service" ]
check "the unit run by the Drive watch is left to it" never_called "unas-kit-drive-watch.service"
check "target restore never restarted nor stopped" never_called "^(restart|stop|try-restart|reload) .*rtslib-fb-targetctl"
check "mount unit never enabled nor started directly" never_called "mnt-iscsi.mount"
check "no backup run without a saved configuration" never_called "unas-iscsi-backup.service"
check "no target configuration invented" test ! -e "$RTSLIB/saveconfig.json"

echo "== second run on the same NAS"
: > "$CALLS"
run_install
check "exit status 0" succeeded
check "units still installed, mode 644" units_installed
check "no template marker left" no_marker_left
check "target restore never restarted nor stopped" never_called "^(restart|stop|try-restart|reload) .*rtslib-fb-targetctl"

echo "== rtslib directory created by the package without the search bit"
new_case
mkdir -p "$RTSLIB/backup"
chmod 600 "$RTSLIB/backup" "$RTSLIB"
run_install
check "exit status 0" succeeded
check "rtslib directory mode 700" has_mode "$RTSLIB" 700
check "rtslib backup directory mode 700" has_mode "$RTSLIB/backup" 700

echo "== after a firmware update: saved configuration only in /persistent"
new_case
echo '{"saved": "in persistent"}' > "$BASE/saveconfig.json"
run_install
check "exit status 0" succeeded
check "configuration restored" cmp -s "$BASE/saveconfig.json" "$RTSLIB/saveconfig.json"
check "restored configuration mode 600" has_mode "$RTSLIB/saveconfig.json" 600
check "backup run once the configuration exists" called "start unas-iscsi-backup.service"

echo "== nginx refuses some rules of the kit"
new_case
echo '{"saved": "in persistent"}' > "$BASE/saveconfig.json"
touch "$STATE/rules-refused"
run_install
check "stops, names the state file" failed_with "nginx runs without some rules of the kit; see /run/unas-kit-nginx.state"
check "units installed all the same" units_installed
check "backup run all the same" called "start unas-iscsi-backup.service"

echo "== live configuration newer than the saved copy"
new_case
mkdir -p "$RTSLIB"
echo '{"saved": "live"}' > "$RTSLIB/saveconfig.json"
echo '{"saved": "in persistent"}' > "$BASE/saveconfig.json"
run_install
check "exit status 0" succeeded
check "live configuration kept" grep -q live "$RTSLIB/saveconfig.json"

echo "== a kit installed before the service had a state directory"
new_case
echo '{"points": 1}' > "$BASE/ui/throughput.json"
echo '{"drive": "4.7.13"}' > "$BASE/ui/versions.json"
mkdir -p "$UNITDIR/unas-kitd.service.d"
printf '[Service]\nExecStart=\nExecStart=%s/ui/unas-kitd \\\n    -throughput-file %s/ui/throughput.json \\\n    -csi-listen 127.0.0.1:16091\n' "$BASE" "$BASE" > "$UNITDIR/unas-kitd.service.d/10-csi.conf"
run_install
check "exit status 0" succeeded
check "the throughput history moved to the state directory" grep -q points "$BASE/state/throughput.json"
check "the versions seen moved to the state directory" grep -q 4.7.13 "$BASE/state/versions.json"
check "nothing of the state left next to the binary" test ! -e "$BASE/ui/throughput.json" -a ! -e "$BASE/ui/versions.json"
check "the service is stopped before its state moves" [ "$(head -n 1 "$CALLS")" = "stop unas-kitd.service" ]
check "the drop-in of the volume API names the new place" grep -q -- "-throughput-file $BASE/state/throughput.json" "$UNITDIR/unas-kitd.service.d/10-csi.conf"
check "the drop-in still runs the binary where it is" grep -q "ExecStart=$BASE/ui/unas-kitd" "$UNITDIR/unas-kitd.service.d/10-csi.conf"

echo "== the version before had a file and a unit that this one no longer has"
new_case
run_install
echo "#!/bin/sh" > "$BASE/old-tool.sh"
echo "[Unit]" > "$BASE/units/unas-old.service"
echo "[Unit]" > "$UNITDIR/unas-old.service"
printf '%s\n' old-tool.sh units/unas-old.service already-gone.sh >> "$BASE/MANIFEST.installed"
echo unas-old.service >> "$BASE/installed-units.platform"
echo unas-gone-after-firmware.service >> "$BASE/installed-units.platform"
: > "$CALLS"
run_install
check "exit status 0" succeeded
check "the file this version no longer has is removed" test ! -e "$BASE/old-tool.sh"
check "the unit template this version no longer has is removed" test ! -e "$BASE/units/unas-old.service"
check "the unit this version no longer installs is stopped and disabled" called "disable --now unas-old.service"
check "that unit is removed from systemd" test ! -e "$UNITDIR/unas-old.service"
check "it is removed before systemd is reloaded" [ "$(grep -n -x -e 'disable --now unas-old.service' -e 'daemon-reload' "$CALLS" | head -n 1 | cut -d: -f2)" = "disable --now unas-old.service" ]
check "a unit a firmware update already removed is left alone" never_called "unas-gone-after-firmware"
check "says what it removed" grep -q "removed the unit unas-old.service" "$ROOT/output"
check "the units of this version are all still installed" units_installed
check "the settings are still there" test -r "$BASE/settings.env"
check "the modules are still there" test -d "$BASE/modules/$(uname -r)"
check "the lists no longer name what was removed" bash -c "! grep -q old '$BASE/MANIFEST.installed' '$BASE/installed-units.platform'"
check "target restore never restarted nor stopped" never_called "^(restart|stop|try-restart|reload|disable) .*rtslib-fb-targetctl"

echo "== a list that names something else than the kit"
for line in settings.env saveconfig.json ../../etc/passwd modules/x.ko /etc/passwd state/throughput.json; do
    new_case
    echo "$line" >> "$BASE/MANIFEST.installed"
    run_install
    check "files, $line: stops, names the line" failed_with "lists '$line', which is not a file of the kit"
    check "files, $line: nothing installed" nothing_installed
    check "files, $line: the settings are still there" test -r "$BASE/settings.env"
done
for line in rtslib-fb-targetctl.service ssh.service ../unas-x.service unas-x.conf "unas-a.service unas-b.service"; do
    new_case
    touch "$UNITDIR/rtslib-fb-targetctl.service" "$UNITDIR/ssh.service"
    echo "$line" >> "$BASE/installed-units.platform"
    PATH="$BIN:$PATH" bash "$ROOT/install.sh" > "$ROOT/output" 2>&1
    STATUS=$?
    check "units, $line: stops, names the line" failed_with "names '$line', which is not a unit of the kit"
    check "units, $line: systemd left alone" test ! -s "$CALLS"
    check "units, $line: the units of others are still there" test -e "$UNITDIR/rtslib-fb-targetctl.service" -a -e "$UNITDIR/ssh.service"
done
new_case
echo "settings.env" >> "$BASE/ui/MANIFEST"
run_install
check "a manifest of this version that names the settings stops the install" failed_with "which is not a file of the kit"
check "nothing installed" nothing_installed

echo "== a directory where the version before had a file"
new_case
run_install
mkdir "$BASE/old-tool.sh"
echo old-tool.sh >> "$BASE/MANIFEST.installed"
run_install
check "stops, says to remove it by hand" failed_with "old-tool.sh is not a plain file"
check "the directory is left" test -d "$BASE/old-tool.sh"

echo "== manifest or list script missing"
new_case
mv "$BASE/ui/MANIFEST" "$ROOT/manifest.moved"
run_install
check "no manifest: stops, names deploy.sh" failed_with "missing $BASE/ui/MANIFEST.*deploy.sh"
check "no manifest: nothing installed" nothing_installed
new_case
mv "$BASE/kit-installed.sh" "$ROOT/lists.moved"
run_install
check "no list script: stops, names deploy.sh" failed_with "missing $BASE/kit-installed.sh.*deploy.sh"
check "no list script: nothing installed" nothing_installed

echo "== key of the releases missing"
new_case
mv "$BASE/release-key.pub" "$ROOT/key.moved"
run_install
check "stops, names the key and deploy.sh" failed_with "missing $BASE/release-key.pub.*deploy.sh"
check "nothing installed" nothing_installed

echo "== settings file missing"
new_case
mv "$BASE/settings.env" "$ROOT/settings.moved"
run_install
check "stops, names settings.env.example" failed_with "settings.env.example"
check "nothing installed" nothing_installed

echo "== POOL_UUID left empty"
new_case
printf 'POOL_UUID=\n' > "$BASE/settings.env"
run_install
check "stops, explains how to list the pools" failed_with "findmnt"
check "nothing installed" nothing_installed

echo "== POOL_UUID holding a shell command"
new_case
# shellcheck disable=SC2016 # the command substitution must reach the settings file unexpanded
printf 'POOL_UUID=$(touch %s/injected)\n' "$ROOT" > "$BASE/settings.env"
run_install
check "stops" failed_with "not a pool identifier"
check "the command was not executed" test ! -e "$ROOT/injected"
check "nothing installed" nothing_installed

echo "== POOL_UUID followed by a second command"
new_case
printf 'POOL_UUID=%s; touch %s/injected\n' "$UUID" "$ROOT" > "$BASE/settings.env"
run_install
check "stops" failed_with "not a pool identifier"
check "the command was not executed" test ! -e "$ROOT/injected"
check "nothing installed" nothing_installed

echo "== POOL_UUID in upper case"
new_case
printf 'POOL_UUID=%s\n' "AAAAAAAA-2222-3333-4444-555555555555" > "$BASE/settings.env"
run_install
check "stops" failed_with "not a pool identifier"
check "nothing installed" nothing_installed

echo "== POOL_UUID set twice"
new_case
printf 'POOL_UUID=99999999-2222-3333-4444-555555555555\nPOOL_UUID=%s\n' "$UUID" > "$BASE/settings.env"
run_install
check "exit status 0" succeeded
check "the last value is used" grep -qx "What=/dev/disk/by-uuid/$UUID" "$UNITDIR/mnt-iscsi.mount"

echo "== Drive volume not mounted"
new_case
mv "$STATE/mounted" "$STATE/unmounted"
run_install
check "stops, names the volume" failed_with "/volume/$UUID is not mounted"
check "nothing installed" nothing_installed

echo "== volume directory named differently from its file system"
new_case
echo "99999999-2222-3333-4444-555555555555" > "$STATE/fs-uuid"
run_install
check "stops, says the layout is not supported" failed_with "not supported"
check "nothing installed" nothing_installed

echo "== no @iscsi subvolume yet"
new_case
mv "$STATE/iscsi-subvolume" "$STATE/no-iscsi-subvolume"
run_install
check "stops, names create-lun-storage.sh" failed_with "create-lun-storage.sh"
check "nothing installed" nothing_installed

echo "== no modules for the running kernel"
new_case
mv "$BASE/modules/$(uname -r)" "$BASE/modules/0.0.0-other"
run_install
check "stops, names build.sh" failed_with "build.sh"
check "nothing installed" nothing_installed

echo "== service binary not executable"
new_case
chmod 644 "$BASE/ui/unas-kitd"
run_install
check "stops, names the binary" failed_with "unas-kitd"
check "nothing installed" nothing_installed

echo "== interface override or its mark missing"
for name in unas-kit-override.js unas-kit-override.js.sha256; do
    new_case
    mv "$BASE/ui/$name" "$ROOT/override.moved"
    run_install
    check "$name: stops, names the file" failed_with "missing $BASE/ui/$name"
    check "$name: nothing installed" nothing_installed
done

echo "== one nginx rule missing"
new_case
mv "$BASE/nginx/shared-runnable-iscsi-flag.conf" "$ROOT/flag.moved"
run_install
check "stops, names the rule" failed_with "shared-runnable-iscsi-flag.conf"
check "nothing installed" nothing_installed

echo "== one unit missing"
new_case
mv "$BASE/units/unas-kit-nginx.service" "$ROOT/unit.moved"
run_install
check "stops, names the unit" failed_with "unas-kit-nginx.service"
check "nothing installed" nothing_installed

echo "== targetcli-fb not installed"
new_case
mv "$BIN/targetctl" "$ROOT/targetctl.moved"
run_install
check "stops, gives the apt command" failed_with "apt-get install --no-install-recommends targetcli-fb"
check "nothing installed" nothing_installed

echo "== not root"
new_case
printf '#!/bin/sh\necho 1000\n' > "$BIN/id"
chmod 755 "$BIN/id"
run_install
check "stops" failed_with "must run as root"
check "nothing installed" nothing_installed

echo "failures: $failures"
[ "$failures" -eq 0 ]
