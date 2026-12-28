"""Run one development command with a shared, size-limited AX Go cache."""

import fcntl
import os
import re
import signal
import stat
import subprocess
import sys
import time
from contextlib import contextmanager
from pathlib import Path


LIMIT = 8 << 30
TARGET = 6 << 30
MARKER = ".ax-dev-cache-v1"
ENTRY = re.compile(r"[0-9a-f]{64}-[ad]")


def cache_path():
    home = Path.home()
    base = home / "Library/Caches" if sys.platform == "darwin" else Path(
        os.environ.get("XDG_CACHE_HOME") or home / ".cache")
    if not base.is_absolute() or ".." in base.parts:
        raise OSError(f"invalid cache base: {base}")
    root = base / "ax-development/go-build"
    # Check each component before creating anything beneath it. Never chmod or
    # take ownership of an existing directory.
    path = home if base.is_relative_to(home) else Path("/")
    for part in (".", *root.relative_to(path).parts):
        path /= part
        try:
            info = path.lstat()
        except FileNotFoundError:
            try:
                path.mkdir(mode=0o700)
            except FileExistsError:  # A concurrent wrapper created it.
                pass
            info = path.lstat()
        private = path in (root.parent, root)
        if (not stat.S_ISDIR(info.st_mode) or info.st_uid not in (0, os.getuid())
                or (info.st_mode & 0o022 and not info.st_mode & stat.S_ISVTX)
                or (private and (info.st_uid != os.getuid() or info.st_mode & 0o077))):
            raise OSError(f"unsafe cache directory: {path}")
    return root


@contextmanager
def directory(name, parent=None):
    fd = os.open(name, os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW, dir_fd=parent)
    try:
        yield fd
    finally:
        os.close(fd)


def lock_file(root):
    # Only claim an empty cache. A nonempty cache must already carry our marker.
    flags = os.O_RDWR | os.O_NOFOLLOW | os.O_NONBLOCK
    names = os.listdir(root)
    if not names:
        flags |= os.O_CREAT
    elif MARKER not in names:
        raise OSError("refusing an unmarked, nonempty Go cache")
    fd = os.open(MARKER, flags, 0o600, dir_fd=root)
    info = os.fstat(fd)
    if (not stat.S_ISREG(info.st_mode) or info.st_uid != os.getuid()
            or info.st_nlink != 1 or info.st_mode & 0o077 or info.st_size):
        os.close(fd)
        raise OSError("unsafe AX cache marker")
    return os.fdopen(fd, "r+b")


def cache_shards(root):
    # Go follows shard paths during automatic trimming and rewrites trim.txt.
    # Check before launching even a non-Go command (e.g. make can invoke Go).
    shards = {}
    uid = os.getuid()
    for name in os.listdir(root):
        key = name.lower()  # Also catch aliases on case-insensitive volumes.
        shard = re.fullmatch("[0-9a-f]{2}", key)
        if not shard and key not in ("trim.txt", "testexpire.txt", "readme", "fuzz"):
            continue
        info = os.stat(name, dir_fd=root, follow_symlinks=False)
        if shard or key == "fuzz":
            safe = stat.S_ISDIR(info.st_mode)
        else:
            safe = stat.S_ISREG(info.st_mode) and info.st_nlink == 1
        if not safe or info.st_uid != uid:
            raise OSError(f"unsafe Go cache path: {name}")
        if shard:
            shards[name] = info.st_mtime_ns
    return shards


def entries(shard, prefix):
    uid = os.getuid()
    for name in os.listdir(shard):
        if not name.startswith(prefix) or not ENTRY.fullmatch(name):
            continue
        info = os.stat(name, dir_fd=shard, follow_symlinks=False)
        mtime = info.st_mtime_ns
        binary = None
        # Go also stores executables in single-file -d directories.
        if stat.S_ISDIR(info.st_mode) and name.endswith("-d"):
            with directory(name, shard) as sub:
                files = os.listdir(sub)
                if len(files) != 1:
                    continue
                binary = files[0]
                info = os.stat(binary, dir_fd=sub, follow_symlinks=False)
                if not info.st_mode & stat.S_IXUSR:
                    continue
        if stat.S_ISREG(info.st_mode) and info.st_uid == uid and info.st_nlink == 1:
            yield mtime, name, binary, max(info.st_size, info.st_blocks * 512)


def trim(root):
    # Drop the shared lock before competing for exclusive access. The last
    # finisher can then always trim, without waiting on a still-running build.
    with lock_file(root) as lock:
        try:
            fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
        except BlockingIOError:
            return
        shards = cache_shards(root)
        last = os.fstat(lock.fileno()).st_mtime_ns
        # New objects change shard mtimes. Periodically catch in-place changes.
        if 0 <= time.time_ns() - last < 300 * 10**9 and max(shards.values(), default=0) < last:
            return
        objects = []
        total = 0
        for s in shards:
            with directory(s, root) as shard:
                for mtime, name, binary, size in entries(shard, s):
                    objects.append((mtime, s, name, binary, size))
                    total += size
        if total > LIMIT:
            objects.sort()
            for _, s, name, binary, size in objects:
                with directory(s, root) as shard:
                    if binary is None:
                        os.unlink(name, dir_fd=shard)
                    else:
                        with directory(name, shard) as sub:
                            os.unlink(binary, dir_fd=sub)
                        os.rmdir(name, dir_fd=shard)
                total -= size
                if total <= TARGET:
                    break
        os.utime(lock.fileno())


def main(argv):
    if not argv:
        sys.exit("usage: python3 scripts/dev-cache.py COMMAND [ARG ...]")
    path = cache_path()
    os.environ["GOCACHE"] = str(path)
    flags = os.environ.get("GOFLAGS")
    os.environ["GOFLAGS"] = f"{flags} -trimpath" if flags else "-trimpath"
    with directory(path) as root:
        with lock_file(root) as lock:
            fcntl.flock(lock, fcntl.LOCK_SH)
            cache_shards(root)
            # Keep the lease in the command even if the wrapper is killed.
            child = subprocess.Popen(argv, pass_fds=(lock.fileno(),))
            for sig in (signal.SIGINT, signal.SIGTERM, signal.SIGHUP, signal.SIGQUIT):
                signal.signal(sig, lambda signum, frame: child.send_signal(signum))
            status = child.wait()
        try:
            trim(root)
        except OSError as err:
            print(f"dev-cache: trim skipped: {err}", file=sys.stderr)
    if status < 0:
        if -status != signal.SIGKILL:
            signal.signal(-status, signal.SIG_DFL)
        os.kill(os.getpid(), -status)
    return status


if __name__ == "__main__":
    try:
        sys.exit(main(sys.argv[1:]))
    except OSError as err:
        sys.exit(f"dev-cache: {err}")
