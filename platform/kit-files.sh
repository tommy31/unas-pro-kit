#!/bin/bash
# Which files of the repository make the kit on a NAS. Sourced by deploy.sh, which copies them over
# SSH, and by package.sh, which puts them in the archive of a release: both send the same files.
# The caller sets HERE, the root of the repository, and defines fail, which prints an error and stops.

# Where the manifest of the kit is on the NAS and in a release. It is under ui/, not at the root: the
# releases up to v0.3.2 refuse an archive with a file at its root they do not know.
MANIFEST=ui/MANIFEST

# Tell whether a script of the kit names this unit or nginx rule: a file that no script names is one
# that nothing installs on the NAS.
named_by_a_script() {
    grep -q -F -- "$(basename "$1")" "$HERE"/platform/nas/*.sh "$HERE"/features/*/nas/*.sh
}

# List what the platform and the features send to the NAS: MEMBERS for tar, SCRIPTS to make executable,
# SKIPPED for the units and nginx rules left out because no script of the kit installs them.
# Two directories holding the same file would overwrite each other on the NAS: that stops the copy.
collect() {
    local dir path seen duplicates
    MEMBERS=()
    SCRIPTS=""
    SKIPPED=""
    seen=""
    for dir in "$HERE/platform/nas" "$HERE"/features/*/nas; do
        [ -d "$dir" ] || continue
        MEMBERS+=(-C "$dir")
        # release-key.pub is the key a NAS verifies a release with before it installs it.
        for path in "$dir"/*.sh "$dir/ui" "$dir/release-key.pub"; do
            [ -e "$path" ] || continue
            MEMBERS+=("$(basename "$path")")
            case $path in *.sh) SCRIPTS="$SCRIPTS $(basename "$path")" ;; esac
        done
        for path in "$dir"/units/* "$dir"/nginx/*; do
            [ -f "$path" ] || continue
            if named_by_a_script "$path"; then
                MEMBERS+=("${path#"$dir"/}")
            else
                SKIPPED="$SKIPPED ${path#"$HERE"/}"
            fi
        done
        seen="$seen$(cd "$dir" && find . -type f ! -name .DS_Store ! -path '*/__pycache__/*' \
            \( -name '*.sh' -o -name release-key.pub -o -path './units/*' -o -path './nginx/*' -o -path './ui/*' \))
"
    done
    duplicates=$(printf '%s' "$seen" | sort | uniq -d)
    [ -z "$duplicates" ] || fail "the same file is in two nas directories of the repository: $(printf '%s' "$duplicates" | tr '\n' ' ')"
    [ -n "$SCRIPTS" ] || fail "no script found under platform/nas and features/*/nas; run deploy.sh from a complete copy of the repository"
}

# Write the manifest of the kit: every file sent to the directory of the kit on the NAS, one path a
# line, itself included. The release after this one removes what it no longer lists, and so does
# install.sh after a copy by hand. The settings of the NAS and its kernel modules are never listed:
# they do not belong to a release.
# Usage, after collect: write_manifest <file to write> <files sent besides those of collect...>
write_manifest() {
    local to=$1
    shift
    {
        COPYFILE_DISABLE=1 tar --exclude __pycache__ --exclude .DS_Store -cf - "${MEMBERS[@]}" | tar -tf - | grep -v '/$'
        printf '%s\n' "$@" "$MANIFEST"
    } | LC_ALL=C sort -u > "$to" || fail "could not write the manifest $to"
    [ -s "$to" ] || fail "the manifest $to is empty"
}
