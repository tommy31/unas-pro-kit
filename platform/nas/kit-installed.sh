#!/bin/bash
# What a version of the kit put on the NAS, kept so that the next version removes what it no longer
# has, and so that a removal takes away what an older version installed.
# Two kinds of lists, both in the directory of the kit, which only root writes:
#   MANIFEST.installed      the files of the kit at the last install.sh, a copy of ui/MANIFEST
#   installed-units.<part>  the systemd units one install script put in place; <part> is platform,
#                           s3 or secrets
# A list is never trusted for a name: a line that is not a file of the kit, or not a unit of the kit,
# stops the script before it removes anything.
# Sourced by the install and uninstall scripts. The caller sets BASE, the directory of the kit, and
# UNITDIR, the directory of the units of systemd, and defines fail, which prints an error and stops.

# Tell whether a name is a file a version of the kit may hold: a script, the release or the key at the
# root, or a file of units/, nginx/ or ui/. Never the settings, the modules, the saved targets, the
# state of the service or these lists.
kit_file() {
    [[ $1 != *..* && $1 != *//* && $1 != */ ]] || return 1
    [[ $1 =~ ^([A-Za-z0-9._-]+\.sh|VERSION|release-key\.pub|(units|nginx|ui)/[A-Za-z0-9._/-]+)$ ]]
}

# Tell whether a name is a unit of the kit, directly in the directory of the units.
kit_unit() {
    [[ $1 =~ ^(unas|mnt)-[a-z0-9-]+\.(service|path|mount)$ ]]
}

# Print the files a manifest lists, sorted. A manifest that is not there lists nothing.
# Usage: files_listed <manifest>
files_listed() {
    local name
    [ -e "$1" ] || return 0
    while IFS= read -r name; do
        kit_file "$name" || fail "$1 lists '$name', which is not a file of the kit; copy the kit again with deploy.sh"
        printf '%s\n' "$name"
    done < "$1" | LC_ALL=C sort -u
}

# Print the units the list of a part names. A list that is not there names nothing.
# Usage: units_recorded <part>
units_recorded() {
    local list=$BASE/installed-units.$1 unit
    [ -e "$list" ] || return 0
    while IFS= read -r unit; do
        kit_unit "$unit" || fail "$list names '$unit', which is not a unit of the kit; remove that line, then run again"
        printf '%s\n' "$unit"
    done < "$list"
}

# Remove the files of the kit that the last install had and that this version no longer lists.
# The first install after this script exists has nothing to compare with, and removes nothing.
remove_files_left() {
    local before now name
    before=$(files_listed "$BASE/MANIFEST.installed") || exit 1
    now=$(files_listed "$BASE/ui/MANIFEST") || exit 1
    [ -n "$before" ] || return 0
    while IFS= read -r name; do
        [ -n "$name" ] || continue
        # A directory or a link in the place of a file of the kit is not something a version put there.
        if [ -L "$BASE/$name" ] || { [ -e "$BASE/$name" ] && [ ! -f "$BASE/$name" ]; }; then
            fail "$BASE/$name is not a plain file; this version no longer has it, remove it by hand, then run again"
        fi
        [ -e "$BASE/$name" ] || continue
        rm -f -- "$BASE/$name"
        echo "unas-kit: removed $name, which this version no longer has"
    done < <(LC_ALL=C comm -23 <(printf '%s\n' "$before") <(printf '%s\n' "$now"))
}

# Keep the files of this version as those of the last install.
record_files() {
    files_listed "$BASE/ui/MANIFEST" > "$BASE/MANIFEST.installed.new" && mv -f "$BASE/MANIFEST.installed.new" "$BASE/MANIFEST.installed" \
        || fail "cannot write $BASE/MANIFEST.installed"
}

# Stop, disable and remove the units a version before installed for a part and that this version no
# longer installs. The caller reloads systemd afterwards.
# Usage: remove_units_left <part> <units this version installs...>
remove_units_left() {
    local part=$1 recorded unit
    shift
    recorded=$(units_recorded "$part") || exit 1
    for unit in $recorded; do
        [[ " $* " != *" $unit "* ]] || continue
        [ -e "$UNITDIR/$unit" ] || continue
        systemctl disable --now "$unit" || fail "cannot stop $unit, which this version no longer installs; check: systemctl status $unit"
        rm -f -- "$UNITDIR/$unit"
        echo "unas-kit: removed the unit $unit, which this version no longer installs"
    done
}

# Keep the units this version installs for a part.
# Usage: record_units <part> <units...>
record_units() {
    local part=$1
    shift
    printf '%s\n' "$@" > "$BASE/installed-units.$part.new" && mv -f "$BASE/installed-units.$part.new" "$BASE/installed-units.$part" \
        || fail "cannot write $BASE/installed-units.$part"
}

# Print the units a version before installed for a part and that the script no longer knows: a removal
# takes them away too.
# Usage: units_unknown <part> <units the script names...>
units_unknown() {
    local part=$1 recorded unit
    shift
    recorded=$(units_recorded "$part") || exit 1
    for unit in $recorded; do
        [[ " $* " == *" $unit "* ]] || printf '%s\n' "$unit"
    done
}
