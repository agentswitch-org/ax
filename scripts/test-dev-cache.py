"""Run with python3 scripts/test-dev-cache.py. No Go installation required."""

import os
import signal
import subprocess
import sys
import tempfile
import unittest
from pathlib import Path


SCRIPT = Path(__file__).with_name("dev-cache.py")
UNIT = 64 * 1024
# Scale down the budget in test processes only, without a production override.
SMALL = """
import runpy, sys
main = runpy.run_path(sys.argv[1])['main']
main.__globals__.update(LIMIT=8*65536, TARGET=6*65536)
sys.exit(main(sys.argv[2:]))
"""


class CacheTest(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        home = Path(tmp.name).resolve()
        self.env = dict(os.environ, HOME=str(home), XDG_CACHE_HOME=str(home / "xdg"), GOFLAGS="-p=2")
        base = home / ("Library/Caches" if sys.platform == "darwin" else "xdg")
        self.cache = base / "ax-development/go-build"
        self.outside = home / "outside"
        self.outside.mkdir()
        self.command = [sys.executable, "-c", SMALL, SCRIPT, sys.executable, "-c"]

    def run_command(self, code="pass", status=0):
        result = subprocess.run(self.command + [code], env=self.env, capture_output=True, timeout=10)
        self.assertEqual(result.returncode, status, result.stderr)
        self.assertEqual(result.stderr, b"")

    def seed(self):
        shard = self.cache / "ab"
        shard.mkdir()
        files = [shard / ("ab" + str(i) * 62 + "-d") for i in range(3)]
        for i, path in enumerate(files):
            path.write_bytes(b"x" * (3 * UNIT))
            os.utime(path, (i, i))
        return files

    def test_overlap_last_failure(self):
        code = "import sys; print('ready', flush=True); input(); sys.exit(29)"
        with subprocess.Popen(self.command + [code], env=self.env, stdin=subprocess.PIPE,
                              stdout=subprocess.PIPE, stderr=subprocess.PIPE) as active:
            self.assertEqual(active.stdout.readline(), b"ready\n")
            cold, warm, hot = self.seed()
            self.run_command()
            self.assertTrue(cold.exists())
            _, errors = active.communicate(b"\n", timeout=10)
            self.assertEqual(active.returncode, 29, errors)
        self.assertFalse(cold.exists())
        self.assertTrue(warm.exists() and hot.exists())

    def test_refuse_unsafe_go_paths_before_launch(self):
        self.run_command()
        other = self.outside / ("d" * 64 + "-a")
        other.write_bytes(b"outside")
        os.utime(other, (0, 0))
        started = self.outside / "started"

        def refused():
            result = subprocess.run([sys.executable, SCRIPT, "touch", started],
                                    env=self.env, capture_output=True, timeout=10)
            self.assertNotEqual(result.returncode, 0)
            self.assertIn(b"unsafe Go cache path", result.stderr)
            self.assertFalse(started.exists())
            self.assertEqual(other.read_bytes(), b"outside")

        for name in ("dd", "AB", "trim.txt", "README", "testexpire.txt", "fuzz"):
            with self.subTest(name=name):
                link = self.cache / name
                link.symlink_to(self.outside if name in ("dd", "AB", "fuzz") else other)
                refused()
                link.unlink()
        os.link(other, self.cache / "trim.txt")
        refused()

    def test_refuse_unmarked_insecure_or_linked_root(self):
        self.cache.parent.mkdir(parents=True, mode=0o700)
        self.cache.mkdir(mode=0o700)
        cold, _, _ = self.seed()

        def refused():
            result = subprocess.run([sys.executable, SCRIPT, "true"], env=self.env, capture_output=True)
            self.assertNotEqual(result.returncode, 0)
            self.assertTrue(cold.exists())

        refused()
        self.cache.rename(self.outside / "unmarked")
        self.run_command()
        cold, _, _ = self.seed()
        self.cache.chmod(0o777)
        refused()
        self.cache.chmod(0o700)
        saved = self.outside / "saved"
        self.cache.rename(saved)
        self.cache.symlink_to(saved)
        refused()

    def test_executable_entry_and_unrelated_files(self):
        self.run_command()
        cold, warm, hot = self.seed()
        cold.unlink()
        cold.mkdir()
        (cold / "tool").write_bytes(b"x" * (3 * UNIT))
        (cold / "tool").chmod(0o755)
        os.utime(cold, (0, 0))
        unrelated = cold.with_name("notes-d")
        unrelated.write_bytes(b"x" * (3 * UNIT))
        folder = cold.with_name("ab" + "a" * 62 + "-d")
        folder.mkdir()
        notes = folder / "notes"
        notes.write_bytes(b"keep")
        os.utime(folder, (0, 0))
        link = cold.with_name("ab" + "f" * 62 + "-d")
        link.symlink_to(unrelated)
        self.run_command()
        self.assertFalse(cold.exists())
        self.assertTrue(warm.exists() and hot.exists() and unrelated.exists())
        self.assertEqual(notes.read_bytes(), b"keep")
        self.assertTrue(link.is_symlink())

    def test_command_and_signal(self):
        code = "import os, sys; print(sys.argv[1], os.environ['GOCACHE'], os.environ['GOFLAGS'])"
        args = [sys.executable, SCRIPT, sys.executable, "-c", code, "* two words"]
        output = subprocess.check_output(args, env=self.env, text=True)
        self.assertEqual(output, f"* two words {self.cache} -p=2 -trimpath\n")
        self.run_command("import os, signal; os.kill(os.getpid(), signal.SIGTERM)", -signal.SIGTERM)


if __name__ == "__main__":
    unittest.main()
