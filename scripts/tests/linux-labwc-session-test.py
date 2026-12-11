#!/usr/bin/env python3
"""Check local launcher identity gates without starting a desktop."""

import json
import os
from pathlib import Path
import runpy
import socket
import tempfile
import unittest

LAUNCHER = runpy.run_path(str(Path(__file__).resolve().parents[1] / "linux-labwc-session.py"))


class LauncherIdentityTest(unittest.TestCase):
    def setUp(self):
        self.root = Path(self.enterContext(tempfile.TemporaryDirectory(prefix="ocu-identity-", dir="/tmp")))
        self.exports = self.root / "labwc"
        self.exports.mkdir(mode=0o700)
        self.listener = self.enterContext(socket.socket(socket.AF_UNIX, socket.SOCK_STREAM))
        self.listener.bind(str(self.root / "wayland-0"))
        self.listener.listen(8)

    def write_snapshot(self, pid, display):
        path = self.exports / f"views-{pid}.json"
        path.write_text(json.dumps({"pid": pid, "version": 1, "wayland_display": display}), encoding="utf-8")
        return path

    def test_exact_kernel_peer(self):
        pid = os.getpid()
        self.write_snapshot(pid, "wayland-0")
        self.assertEqual(LAUNCHER["display_for"](self.root, pid), "wayland-0")

    def test_snapshot_pid_cannot_substitute_for_kernel_peer(self):
        wrong_pid = os.getpid() + 1
        self.write_snapshot(wrong_pid, "wayland-0")
        with self.assertRaisesRegex(ValueError, "peer is not the launched compositor"):
            LAUNCHER["display_for"](self.root, wrong_pid)

    def test_snapshot_cannot_redirect_outside_runtime(self):
        pid = os.getpid()
        self.write_snapshot(pid, "../wayland-0")
        with self.assertRaisesRegex(ValueError, "readiness snapshot does not name"):
            LAUNCHER["display_for"](self.root, pid)

    def test_publicly_writable_snapshot_refused(self):
        pid = os.getpid()
        self.write_snapshot(pid, "wayland-0").chmod(0o666)
        with self.assertRaisesRegex(ValueError, "untrusted labwc readiness"):
            LAUNCHER["display_for"](self.root, pid)


if __name__ == "__main__":
    unittest.main()
