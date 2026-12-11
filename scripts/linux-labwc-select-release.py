#!/usr/bin/env python3
"""Select a staged labwc/OCU pair without restarting a desktop session."""

import argparse
import fcntl
import hashlib
import os
from pathlib import Path
import re
import stat
import sys
import tempfile


def release_name(value):
    if value == "none" or not re.fullmatch(r"[a-zA-Z0-9][a-zA-Z0-9._-]{0,79}", value):
        raise argparse.ArgumentTypeError("invalid release name")
    return value


def checksum(value):
    if not re.fullmatch(r"[0-9a-f]{64}", value):
        raise argparse.ArgumentTypeError("expected a lowercase SHA-256 digest")
    return value


def trusted(info, label, predicate):
    if not predicate(info.st_mode) or info.st_uid != os.geteuid() or info.st_mode & 0o022:
        raise ValueError(f"{label} must have the expected type, belong to the caller, and not be writable by others")


def check_directory(path):
    trusted(path.lstat(), path, stat.S_ISDIR)


def verify_binary(path, expected):
    fd = os.open(path, os.O_RDONLY | os.O_NONBLOCK | os.O_NOFOLLOW | os.O_CLOEXEC)
    with os.fdopen(fd, "rb") as binary:
        info = os.fstat(binary.fileno())
        trusted(info, path, stat.S_ISREG)
        if not info.st_mode & stat.S_IXUSR:
            raise ValueError(f"not executable by its owner: {path}")
        if info.st_mode & (stat.S_ISUID | stat.S_ISGID):
            raise ValueError(f"unexpected set-ID bits: {path}")
        if hashlib.file_digest(binary, "sha256").hexdigest() != expected:
            raise ValueError(f"SHA-256 mismatch: {path}")


def current_release(current):
    try:
        target = os.readlink(current)
    except FileNotFoundError:
        return "none"
    prefix, sep, name = target.partition("/")
    if prefix != "releases" or not sep:
        raise ValueError("current does not point to a managed release")
    try:
        return release_name(name)
    except argparse.ArgumentTypeError as error:
        raise ValueError("current does not point to a managed release") from error


def activate(root, expected, release, labwc_hash, ocu_hash):
    # The operator supplies a private root on a local filesystem. Reject symlink
    # release directories and binaries; do not follow the existing selector.
    check_directory(root)
    root = root.resolve(strict=True)
    releases = root / "releases"
    check_directory(releases)
    fd = os.open(root / ".selection.lock", os.O_RDWR | os.O_CREAT | os.O_NOFOLLOW |
                 os.O_NONBLOCK | os.O_CLOEXEC, 0o600)
    with os.fdopen(fd, "rb+") as lock:
        trusted(os.fstat(lock.fileno()), "selection lock", stat.S_ISREG)
        fcntl.flock(lock, fcntl.LOCK_EX)
        current = root / "current"
        previous = current_release(current)
        if previous != expected:
            raise ValueError(f"expected current release {expected!r}, found {previous!r}")
        candidate = releases / release
        check_directory(candidate)
        verify_binary(candidate / "labwc", labwc_hash)
        verify_binary(candidate / "open-computer-use", ocu_hash)
        if previous != release:
            with tempfile.TemporaryDirectory(dir=root, prefix=".selection-") as temp:
                pending = Path(temp) / "current"
                pending.symlink_to(f"releases/{release}")
                os.replace(pending, current)
            directory = os.open(root, os.O_RDONLY | os.O_DIRECTORY | os.O_CLOEXEC)
            try:
                os.fsync(directory)
            finally:
                os.close(directory)
        return previous


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--root", required=True, type=Path)
    parser.add_argument("--expect", required=True, type=lambda value: value if value == "none" else release_name(value))
    parser.add_argument("--release", required=True, type=release_name)
    parser.add_argument("--labwc-sha256", required=True, type=checksum)
    parser.add_argument("--ocu-sha256", required=True, type=checksum)
    args = parser.parse_args()
    try:
        previous = activate(args.root, args.expect, args.release, args.labwc_sha256, args.ocu_sha256)
    except (OSError, ValueError) as error:
        parser.exit(1, f"Selection failed: {error}. Recheck current before retrying.\n")
    print(f"Previous release: {previous}\nSelected release: {args.release}")


if __name__ == "__main__":
    main()
