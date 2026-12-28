"""Private AX smoke ownership checks; no AX binary or live Sessions required."""

import json
import os
from pathlib import Path
import runpy
import tempfile
import unittest
from unittest.mock import patch


@unittest.skipUnless(os.name == "posix", "requires flock")
class PrivateOwnerTest(unittest.TestCase):
    def setUp(self):
        parity = runpy.run_path(str(Path(__file__).with_name("omp-terminal-parity.py")))
        self.oz = parity["load_omp_zoom_module"]()
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.root = Path(tmp.name)
        self.sid = "01234567-89ab-4def-8123-456789abcdef"
        self.run_id = "a" * 32
        claims = self.root / "STATE_HOME" / "ax" / "claims"
        claims.mkdir(parents=True)
        self.claim = (claims / self.sid).open("wb")
        self.addCleanup(self.claim.close)
        self.oz.fcntl.flock(self.claim, self.oz.fcntl.LOCK_EX)

    def test_empty_census_before_and_after_kill(self):
        row = dict(session_id=self.sid, run_id=self.run_id, harness="omp", dir=str(self.root / "project"))
        replies = iter([[], [row], [], []])
        killed = []

        def command(env, cwd, ax, op, *args):
            if op == "kill":
                killed.append(args)
                return ""
            return json.dumps({"supervisors": next(replies)})

        def advance(_):
            # The listener has closed, but the process group hasn't exited
            # until the first post-kill wait. An empty census must not suffice.
            if killed:
                self.claim.close()

        with patch.object(self.oz, "run_cmd", command), patch.object(self.oz.time, "sleep", advance):
            self.oz.stop_private_omp({}, self.root, Path("ax"), self.sid, self.run_id)
        self.assertEqual(killed, [(self.sid,)])
        self.assertTrue(self.claim.closed)

    def test_unknown_launch_cannot_hide_a_held_claim(self):
        with patch.object(self.oz, "run_cmd", return_value='{"supervisors":[]}'), \
                patch.object(self.oz.time, "monotonic", side_effect=[0, 10]):
            with self.assertRaisesRegex(RuntimeError, self.sid):
                self.oz.stop_private_omp({}, self.root, Path("ax"), None, None)


if __name__ == "__main__":
    unittest.main()
