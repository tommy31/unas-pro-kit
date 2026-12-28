#!/bin/bash
# Build the archive of a release of the kit: what deploy.sh copies to a NAS, without the settings of
# one NAS and without the kernel modules, which are built for one kernel. The archive unpacks in the
# directory of the kit on the NAS: scripts at its root, units in units/, nginx rules in nginx/, the
# service binary and the interface override in ui/, and the release it holds in VERSION.
# SHA256SUMS, written next to the archive, is the file a release signs.
# Build the service binary, the binary of the Secrets API and the interface override first (see
# docs/installation.md and features/secrets/README.md).
# Usage: ./package.sh <version> [output directory]
# Example: ./package.sh v0.3.0
set -euo pipefail

HERE=$(cd "$(dirname "$0")" && pwd)
# What platform/ui/build.js makes: the script nginx appends to the main script of Drive, and its mark.
OVERRIDE="unas-kit-override.js unas-kit-override.js.sha256"

# Print an error with its remediation and stop.
fail() { echo "package: ERROR: $*" >&2; exit 1; }

# named_by_a_script and collect: which files of the repository go to the NAS.
# shellcheck source=platform/kit-files.sh
. "$HERE/platform/kit-files.sh"

[ $# -ge 1 ] && [ $# -le 2 ] || fail "usage: ./package.sh <version> [output directory]"
VERSION=$1
OUT=${2:-$HERE/out/release}
[[ $VERSION =~ ^v[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.]+)?$ ]] || fail "the version must look like v1.2.3 or v1.2.3-rc.1, got: $VERSION"
tar --version 2>/dev/null | grep -q 'GNU tar' || fail "GNU tar is needed; run package.sh on Linux or in a Linux container"
command -v sha256sum >/dev/null || fail "sha256sum is needed; run package.sh on Linux or in a Linux container"
[ -x "$HERE/out/ui/unas-kitd" ] || fail "missing out/ui/unas-kitd; build the service first (see docs/installation.md)"
# The Secrets API is installed on request, but its binary is in every release: a NAS that has the
# vault gets the binary of the release it runs, and its manifest never loses a file it still needs.
[ -x "$HERE/out/ui/unas-secretsd" ] || fail "missing out/ui/unas-secretsd; build the Secrets API first (see features/secrets/README.md)"
for name in $OVERRIDE; do
    [ -r "$HERE/out/ui/$name" ] || fail "missing out/ui/$name; build the interface override first: node platform/ui/build.js (see docs/installation.md)"
done
(cd "$HERE/out/ui" && sha256sum --quiet -c unas-kit-override.js.sha256) || fail "out/ui/unas-kit-override.js does not match its mark; build the interface override again"

collect
mkdir -p "$OUT" || fail "cannot create $OUT"
ARCHIVE=unas-pro-kit-$VERSION.tar.gz
printf '%s\n' "$VERSION" > "$OUT/VERSION" || fail "cannot write in $OUT"
mkdir -p "$OUT/ui" || fail "cannot write in $OUT"
# shellcheck disable=SC2086
write_manifest "$OUT/$MANIFEST" ui/unas-kitd ui/unas-secretsd $(printf 'ui/%s ' $OVERRIDE) VERSION

# Every file belongs to root in the archive and carries one date, SOURCE_DATE_EPOCH or else the
# date of the commit: two builds of the same commit give the same archive.
STAMP=${SOURCE_DATE_EPOCH:-$(git -C "$HERE" log -1 --format=%ct 2>/dev/null)} || fail "no date for the files: set SOURCE_DATE_EPOCH, or run package.sh in a git checkout"
[[ $STAMP =~ ^[0-9]+$ ]] || fail "SOURCE_DATE_EPOCH must be a number of seconds, got: $STAMP"
# shellcheck disable=SC2086
tar --owner=0 --group=0 --numeric-owner --mtime="@$STAMP" --exclude __pycache__ --exclude .DS_Store -cf - \
    "${MEMBERS[@]}" -C "$HERE/out" ui/unas-kitd ui/unas-secretsd $(printf 'ui/%s ' $OVERRIDE) -C "$OUT" VERSION "$MANIFEST" \
    | gzip -n > "$OUT/$ARCHIVE" || fail "could not write $OUT/$ARCHIVE"
(cd "$OUT" && sha256sum "$ARCHIVE" > SHA256SUMS) || fail "could not write $OUT/SHA256SUMS"

echo "package: $OUT/$ARCHIVE"
echo "package: $OUT/SHA256SUMS"
for path in $SKIPPED; do
    echo "package: not included: $path (no script of the kit installs it)"
done
