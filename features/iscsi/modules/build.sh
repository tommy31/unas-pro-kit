#!/bin/bash
# Build the LIO iSCSI target modules for the kernel of a UNAS Pro (arm64). The kernel release is read from
# the headers of the NAS; tried with 5.10.216-alpine-unas and 6.12.100-alpine-unas.
# Runs inside a debian:trixie arm64 container. Inputs: /in (read-only, files copied from the UNAS).
# Outputs: /out/*.ko, /out/undefined-symbols.txt, and in /out/modules/<kernel release>/ the three modules
# the NAS loads, stripped, with their SHA256SUMS. Nothing is sent to the UNAS.
set -euo pipefail

for f in /in/kheaders.tar.xz /in/config.gz; do
    [ -r "$f" ] || { echo "ERROR: missing input $f" >&2; exit 1; }
done

mkdir -p /out /work

export DEBIAN_FRONTEND=noninteractive
apt-get update -qq
apt-get install -y -qq --no-install-recommends \
    build-essential bc flex bison libssl-dev libelf-dev xz-utils wget ca-certificates kmod cpio python3 >/dev/null

# The release of the running kernel, as its headers give it: the vanilla version, then Ubiquiti's suffix.
RELEASE=$(tar -xOf /in/kheaders.tar.xz ./include/generated/utsrelease.h | sed -n 's/^#define UTS_RELEASE "\(.*\)"$/\1/p')
[[ "$RELEASE" =~ ^([0-9]+)\.[0-9]+\.[0-9]+ ]] \
    || { echo "ERROR: no kernel release in /in/kheaders.tar.xz (got '$RELEASE'); copy it again from the NAS" >&2; exit 1; }
KVER=${BASH_REMATCH[0]}
LOCALVER=${RELEASE#"$KVER"}
SRC=/work/linux-${KVER}
TARBALL=/work/linux-${KVER}.tar.xz
URL=https://cdn.kernel.org/pub/linux/kernel/v${BASH_REMATCH[1]}.x/linux-${KVER}.tar.xz
echo "=== building for $RELEASE ==="

[ -s "$TARBALL" ] || wget -q --timeout=60 -O "$TARBALL" "$URL"
[ -d "$SRC" ] || tar -C /work -xf "$TARBALL"
cd "$SRC"

# Ubiquiti's real headers win over vanilla ones: struct layouts must match the running kernel.
tar -xf /in/kheaders.tar.xz
# The headers of the NAS come without their comments, and a kernel that keeps its generated atomic headers
# in their own directory refuses them without the checksum their last comment holds: take them back from
# the vanilla sources.
if [ -d include/linux/atomic ]; then
    tar -xf "$TARBALL" --strip-components=1 "linux-${KVER}/include/linux/atomic"
fi

zcat /in/config.gz > .config
./scripts/config --module TARGET_CORE --module TCM_IBLOCK --module TCM_FILEIO --module ISCSI_TARGET \
    --disable TCM_PSCSI --disable TCM_USER2 --disable LOOPBACK_TARGET --disable ISCSI_TARGET_CXGB4
make olddefconfig LOCALVERSION=${LOCALVER} >/dev/null

# Any option that changed besides the target ones would mean a different ABI than the UNAS kernel.
echo "=== config diff vs UNAS ==="
diff <(zcat /in/config.gz | grep -E '^(CONFIG|# CONFIG)' | sort) <(grep -E '^(CONFIG|# CONFIG)' .config | sort) || true

# prepare0 + scripts is enough for external modules; the full "prepare" also builds the vdso, which we do not need.
make -j"$(nproc)" LOCALVERSION=${LOCALVER} prepare0 scripts
# The module linker script is normally produced by modules_prepare; preprocess it directly.
gcc -E -P -nostdinc -Iarch/arm64/include -Iarch/arm64/include/generated -Iinclude -Iinclude/generated \
    -include include/linux/kconfig.h -D__KERNEL__ -D__ASSEMBLY__ -DLINKER_SCRIPT \
    -x assembler-with-cpp -o scripts/module.lds scripts/module.lds.S

# Vanilla Kconfig drops Ubiquiti-only options (CONFIG_UI_*, CONFIG_UBNT_*), yet their headers test them.
# Restore Ubiquiti's own autoconf.h and add only the target options on top.
tar -xf /in/kheaders.tar.xz ./include/generated/autoconf.h
for opt in TARGET_CORE TCM_IBLOCK TCM_FILEIO ISCSI_TARGET; do
    printf '#define CONFIG_%s_MODULE 1\n' "$opt" >> include/generated/autoconf.h
done
# A recent kernel writes the text options of auto.conf without their quotes, and a quoted one breaks the
# shell tests of its Makefile: write them the way this kernel does.
UNQUOTE='s/^([^=]+)="(.*)"$/\1=\2/'
! grep -q '^CONFIG_CC_VERSION_TEXT="' include/config/auto.conf || UNQUOTE=''
zcat /in/config.gz | grep -E '^CONFIG_' | sed -E "$UNQUOTE" | while IFS= read -r line; do
    grep -qxF "$line" include/config/auto.conf || echo "$line" >> include/config/auto.conf
done

# Ubiquiti's kernel uses ftrace CALL_OPS (CONFIG_DYNAMIC_FTRACE_WITH_CALL_OPS=y, CONFIG_FUNCTION_ALIGNMENT=8):
# two NOPs before each 8-byte-aligned function entry and two after. Vanilla sources that do not know the
# option need the flags by hand, or the kernel logs "Misaligned patch-site" and disables ftrace when the
# module loads.
FTRACE_FLAGS=()
if grep -qx 'CONFIG_DYNAMIC_FTRACE_WITH_CALL_OPS=y' <(zcat /in/config.gz) && ! grep -q DYNAMIC_FTRACE_WITH_CALL_OPS arch/arm64/Kconfig; then
    FTRACE_FLAGS=(CC_FLAGS_FTRACE=-fpatchable-function-entry=4,2 KCFLAGS=-fmin-function-alignment=8)
fi
make -j"$(nproc)" LOCALVERSION=${LOCALVER} KBUILD_MODPOST_WARN=1 M=drivers/target "${FTRACE_FLAGS[@]}" modules

find drivers/target -name '*.ko' -exec cp -v {} /out/ \;
echo "=== vermagic ==="
for m in /out/*.ko; do printf '%s: ' "$(basename "$m")"; modinfo -F vermagic "$m"; done
echo "=== undefined symbols ==="
for m in /out/*.ko; do nm -u "$m" | awk '{print $2}'; done | sort -u > /out/undefined-symbols.txt
wc -l /out/undefined-symbols.txt

# What the NAS loads: debug information removed, and checksums that load-modules.sh verifies at each boot.
DEPLOY=/out/modules/${KVER}${LOCALVER}
mkdir -p "$DEPLOY"
for name in target_core_mod target_core_file iscsi_target_mod; do
    strip --strip-debug -o "$DEPLOY/$name.ko" "/out/$name.ko"
done
(cd "$DEPLOY" && sha256sum ./*.ko > SHA256SUMS)
echo "=== modules to deploy ==="
ls -l "$DEPLOY"
