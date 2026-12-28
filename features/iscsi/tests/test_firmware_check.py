"""Unit tests of firmware_check, run against firmware images made here.

An image is laid out as Ubiquiti lays its own: "UBNT" and the version, then parts, each with a mark,
a name, five numbers and its bytes. The kernel is packed with gzip and holds its configuration.
"""
import contextlib
import gzip
import io
import os
import struct
import sys
import tempfile
import unittest

sys.path.insert(0, os.path.join(os.path.dirname(os.path.abspath(__file__)), "..", "modules"))
import firmware_check  # noqa: E402

RELEASE = "5.10.216-alpine-unas"
CONFIG = "CONFIG_MODULES=y\nCONFIG_CONFIGFS_FS=y\n# CONFIG_MODVERSIONS is not set\nCONFIG_HZ=250\n"
STATUS = "Package: unifi-drive\nStatus: install ok installed\nVersion: 4.6.8\n\nPackage: nginx\nVersion: 1.30.7\n\nPackage: cowsay\nVersion: 1\n"


def part(mark, name, body):
    """Return one part of an image."""
    return mark + name.encode().ljust(32, b"\x00") + struct.pack(">5I", 1, 0, 0, len(body), len(body)) + body


def kernel(release=RELEASE, config=CONFIG):
    """Return a packed kernel that tells this release and holds this configuration."""
    told = f"Linux version {release} (bdd@builder) #1 SMP\n".encode()
    plain = told + b"IKCFG_ST" + gzip.compress(config.encode()) + b"IKCFG_ED"
    return b"\xd0\x0d\xfe\xed" + gzip.compress(plain.ljust(firmware_check.KERNEL_MIN, b"\x00"))


def image(*held):
    """Return an image with these parts."""
    return b"UBNT" + b"UNASPRO.al324.v6.1.12".ljust(256, b"\x00") + b"".join(held)


def run(data, *options):
    """Run the script on an image and return its exit status and what it printed."""
    with tempfile.NamedTemporaryFile(suffix=".bin") as file:
        file.write(data)
        file.flush()
        out = io.StringIO()
        with contextlib.redirect_stdout(out), contextlib.redirect_stderr(out):
            status = firmware_check.main([file.name, *options])
    return status, out.getvalue()


class FirmwareCheckTest(unittest.TestCase):
    """What the script tells of an image, and when it asks for new modules."""

    def test_same_release_loads_the_modules(self):
        status, told = run(image(part(b"FILE", "kernel", kernel()), part(b"FILE", "dpkg-status", STATUS.encode())))
        self.assertEqual(status, 0, told)
        self.assertIn("firmware: UNASPRO.al324.v6.1.12", told)
        self.assertIn(f"kernel:   Linux version {RELEASE} (bdd@builder)", told)
        self.assertIn("the modules of the kit are still needed", told)
        self.assertIn("package:  unifi-drive 4.6.8", told)
        self.assertIn("package:  nginx 1.30.7", told)
        self.assertNotIn("cowsay", told)
        self.assertIn("the modules of the kit load on this kernel", told)

    def test_another_release_needs_new_modules(self):
        newer = image(part(b"FILE", "kernel", kernel(release="5.10.230-alpine-unas")))
        status, told = run(newer)
        self.assertEqual(status, 1, told)
        self.assertIn(f"the kernel release is 5.10.230-alpine-unas, the modules of the kit are built for {RELEASE}", told)
        status, told = run(newer, "--release", "5.10.230-alpine-unas")
        self.assertEqual(status, 0, told)

    def test_a_kernel_that_refuses_foreign_modules_needs_new_ones(self):
        for config, reason in (
            (CONFIG.replace("# CONFIG_MODVERSIONS is not set", "CONFIG_MODVERSIONS=y"), "CONFIG_MODVERSIONS is set"),
            (CONFIG + "CONFIG_MODULE_SIG_FORCE=y\n", "CONFIG_MODULE_SIG_FORCE is set"),
            (CONFIG.replace("CONFIG_CONFIGFS_FS=y\n", ""), "CONFIG_CONFIGFS_FS is not y"),
        ):
            status, told = run(image(part(b"FILE", "kernel", kernel(config=config))))
            self.assertEqual(status, 1, told)
            self.assertIn(reason, told)

    def test_lio_built_by_ubiquiti_is_told(self):
        status, told = run(image(part(b"PART", "kernel", kernel(config=CONFIG + "CONFIG_TARGET_CORE=m\n"))))
        self.assertEqual(status, 0, told)
        self.assertIn("built by Ubiquiti in this kernel", told)

    def test_the_options_that_differ_from_the_nas_are_listed(self):
        changed = CONFIG.replace("CONFIG_HZ=250", "CONFIG_HZ=1000") + "CONFIG_WQ_WATCHDOG=y\n"
        with tempfile.NamedTemporaryFile(suffix=".gz") as reference:
            reference.write(gzip.compress((CONFIG + "CONFIG_OLD=y\n").encode()))
            reference.flush()
            status, told = run(image(part(b"FILE", "kernel", kernel(config=changed))), "--config", reference.name)
        self.assertEqual(status, 0, told)
        self.assertIn("options that differ from the kernel of the NAS: 3", told)
        self.assertIn("  CONFIG_HZ: 250 -> 1000", told)
        self.assertIn("  CONFIG_OLD: y -> not set", told)
        self.assertIn("  CONFIG_WQ_WATCHDOG: not set -> y", told)

    def test_what_cannot_be_read_is_an_error(self):
        whole = kernel()
        small = firmware_check.KERNEL_MIN
        cases = {
            "it does not start with UBNT": b"HSQS" + b"\x00" * 300,
            "the image has no part 'kernel'": image(part(b"FILE", "uboot", b"x" * 64)),
            "no kernel found": image(part(b"FILE", "kernel", b"\x1f\x8b\x08 not a kernel" * 4)),
            "the kernel does not tell its version": image(part(b"FILE", "kernel", gzip.compress(b"\x00" * small))),
            "the kernel does not hold its configuration": image(part(b"FILE", "kernel", gzip.compress(b"Linux version 1 x\n".ljust(small, b"\x00")))),
            # A part cut short is not a part: the image then has no kernel.
            "has no part 'kernel'": image(part(b"FILE", "kernel", whole)[:-10]),
        }
        for reason, data in cases.items():
            status, told = run(data)
            self.assertEqual(status, 2, reason + ": " + told)
            self.assertIn(reason, told)
        status, told = run(image(part(b"FILE", "kernel", whole)), "--config", "/nonexistent/config.gz")
        self.assertEqual(status, 2, told)
        with contextlib.redirect_stderr(io.StringIO()):
            self.assertEqual(firmware_check.main(["/nonexistent/image.bin"]), 2)


if __name__ == "__main__":
    unittest.main()
