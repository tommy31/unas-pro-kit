#!/usr/bin/env python3
"""Tell, from a firmware image of UniFi OS, whether the LIO modules of the kit still load on it.

The modules of the kit are built for one kernel release. A firmware that brings another release, or
a kernel that checks the version of each symbol, needs new modules before the NAS is updated: with
the old ones no iSCSI target comes back. This reads the image as Ubiquiti publishes it and changes
nothing, on the workstation or on the NAS.

Usage:
    firmware_check.py <image.bin> [--release 5.10.216-alpine-unas] [--config from-unas/config.gz]

--release is the kernel release the modules of the kit were built for. --config is the kernel
configuration copied from the NAS at step 2 of docs/installation.md: with it, the options the
firmware changes are listed. Exit status: 0 when the modules of the kit load on this firmware, 1
when they must be built again, 2 when the image cannot be read.
"""
import argparse
import gzip
import re
import struct
import sys
import zlib

MAGIC = b"UBNT"
# A part of the image: a mark, a name of 32 bytes, then five numbers, the fourth being its length.
PART_HEAD = 56
PART_MARKS = (b"FILE", b"PART")
# The largest kernel the script unpacks, and the smallest it takes for one.
KERNEL_MAX = 256 << 20
KERNEL_MIN = 4 << 20
# What the kernel must have, or not have, for a module built elsewhere to load.
NEEDED = {"CONFIG_MODULES": "y", "CONFIG_CONFIGFS_FS": "y"}
REFUSING = ("CONFIG_MODVERSIONS", "CONFIG_MODULE_SIG_FORCE")
PACKAGES = ("unifi-core", "unifi-drive", "uos", "nginx", "postgresql-14", "python3")


class Unreadable(Exception):
    """The image is not one this script can read."""


def parts(image):
    """Return the parts of a firmware image, by name."""
    if image[:4] != MAGIC:
        raise Unreadable("not a firmware image of UniFi OS: it does not start with UBNT")
    found = {}
    for mark in PART_MARKS:
        for hit in re.finditer(re.escape(mark) + rb"[A-Za-z0-9_.\-]{2,31}\x00", image):
            head = image[hit.start():hit.start() + PART_HEAD]
            name = head[4:36].split(b"\x00")[0].decode()
            length = struct.unpack(">5I", head[36:56])[3]
            start = hit.start() + PART_HEAD
            if 0 < length <= len(image) - start:
                found.setdefault(name, image[start:start + length])
    return found


def kernel_of(part):
    """Return the kernel a part holds, unpacked."""
    for hit in re.finditer(rb"\x1f\x8b\x08", part):
        unpacker = zlib.decompressobj(31)
        try:
            kernel = unpacker.decompress(part[hit.start():], KERNEL_MAX)
        except zlib.error:
            continue
        if len(kernel) >= KERNEL_MIN:
            return kernel
    raise Unreadable("no kernel found in the part 'kernel' of the image")


def version_of(kernel):
    """Return the release of a kernel, and the line that tells how it was built."""
    told = re.search(rb"Linux version (\S+) [^\n]{0,300}", kernel)
    if told is None:
        raise Unreadable("the kernel does not tell its version")
    return told.group(1).decode(), told.group(0).decode(errors="replace")


def config_of(kernel):
    """Return the configuration a kernel was built with, as {option: value}."""
    start = kernel.find(b"IKCFG_ST")
    end = kernel.find(b"IKCFG_ED", start)
    if start < 0 or end < 0:
        raise Unreadable("the kernel does not hold its configuration")
    return options(gzip.decompress(kernel[start + 8:end]).decode())


def options(text):
    """Return the options a kernel configuration sets, as {option: value}."""
    return dict(re.findall(r"^(CONFIG_\w+)=(.*)$", text, re.M))


def packages_of(status):
    """Return the version of each package a dpkg status file lists."""
    return dict(re.findall(r"^Package: (\S+)\n(?:.+\n)*?Version: (\S+)", status, re.M))


def verdict(release, config, wanted):
    """Return why the modules built for the release wanted do not load on this kernel: nothing when they do."""
    reasons = []
    if release != wanted:
        reasons.append(f"the kernel release is {release}, the modules of the kit are built for {wanted}")
    for option, value in NEEDED.items():
        if config.get(option) != value:
            reasons.append(f"{option} is not {value}")
    for option in REFUSING:
        if config.get(option) == "y":
            reasons.append(f"{option} is set: the kernel refuses a module built elsewhere")
    return reasons


def report(image, wanted, reference):
    """Print what the image holds, and return the reasons to build the modules again."""
    held = parts(image)
    if "kernel" not in held:
        raise Unreadable("the image has no part 'kernel'")
    kernel = kernel_of(held["kernel"])
    release, built = version_of(kernel)
    config = config_of(kernel)
    print("firmware:", image[4:260].split(b"\x00")[0].decode(errors="replace"))
    print("kernel:  ", built)
    if config.get("CONFIG_TARGET_CORE") in ("y", "m"):
        print("LIO:      built by Ubiquiti in this kernel: the modules of the kit may no longer be needed")
    else:
        print("LIO:      not in this kernel: the modules of the kit are still needed")
    listed = packages_of(held["dpkg-status"].decode(errors="replace")) if "dpkg-status" in held else {}
    for name in PACKAGES:
        if name in listed:
            print(f"package:  {name} {listed[name]}")
    if reference is not None:
        changed = sorted(o for o in set(config) | set(reference) if config.get(o) != reference.get(o))
        print(f"options that differ from the kernel of the NAS: {len(changed)}")
        for option in changed:
            print(f"  {option}: {reference.get(option, 'not set')} -> {config.get(option, 'not set')}")
    return verdict(release, config, wanted)


def main(argv):
    """Read the arguments, print the report and return the exit status."""
    parser = argparse.ArgumentParser(description="Tell whether the LIO modules of the kit load on a firmware of UniFi OS.")
    parser.add_argument("image", help="firmware image, as Ubiquiti publishes it")
    parser.add_argument("--release", default="5.10.216-alpine-unas", help="kernel release the modules of the kit were built for")
    parser.add_argument("--config", help="kernel configuration copied from the NAS (config.gz), to list what changes")
    args = parser.parse_args(argv)
    try:
        with open(args.image, "rb") as file:
            image = file.read()
        reference = None
        if args.config:
            with gzip.open(args.config, "rt") as file:
                reference = options(file.read())
        reasons = report(image, args.release, reference)
    except (OSError, Unreadable, EOFError, zlib.error) as error:
        print(f"ERROR: {error}", file=sys.stderr)
        return 2
    if reasons:
        print("verdict:  build the modules again before the update:")
        for reason in reasons:
            print("  -", reason)
        return 1
    print("verdict:  the modules of the kit load on this kernel. An option that differs can still change")
    print("          what a module reads in the kernel: check the health of the kit after the update.")
    return 0


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
