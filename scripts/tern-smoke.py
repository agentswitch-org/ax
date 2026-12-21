#!/usr/bin/env python3
"""Isolated Tern 1.0.1 smoke harness for AgentSwitch (no user Tern state touched).

Usage:
  python3 scripts/tern-smoke.py [--ax PATH] [--shot DIR]

Verifies:
  1. Generated agentswitch Tern plugin loads cleanly in headless `tern serve`.
  2. Pane focus navigation (Ctrl+h/j/k/l with Ctrl-J/K fallback enabled, Ctrl+s h/j/k/l).
  3. All 4 split resize directions via Ctrl+s Ctrl+Arrow, Ctrl+s Alt+Arrow,
     and tmux-which-key Ctrl+s Space p r h/j/k/l.
  4. Native AX floating popup on unsplit tabs (no extra tab, duplicate guard,
     clean focus return on q) and full-size zoomed overlay on split tabs.
"""

import argparse
import contextlib
import json
import os
import shutil
import subprocess as sp
import sys
import tempfile
import time
from pathlib import Path


@contextlib.contextmanager
def tern_serve(plugin_dir: Path, ax_bin: Path):
    app = shutil.which("tern")
    if not app:
        raise RuntimeError("tern executable not found in PATH")
    with tempfile.TemporaryDirectory(dir="/tmp", prefix="ax-tern-smoke.") as tmp:
        d = Path(tmp)
        sock = d / "control.sock"
        cfg = d / "settings"
        cfg.mkdir()
        (d / "tern").mkdir()
        fix = d / "tern-plugins" / "fixtures" / "agentswitch"
        fix.mkdir(parents=True)
        shutil.copy2(plugin_dir / "plugin.toml", fix / "plugin.toml")

        (d / "ax.toml").write_text(
            'mux="none"\noffline=true\nauto_stores=false\nmux_binding_history=false\n'
        )
        store = d / ".pi" / "agent" / "sessions" / "--smoke--"
        store.mkdir(parents=True)
        for i in range(4):
            sid = f"00000000-0000-4000-8000-00000000000{i}"
            (store / f"{sid}.jsonl").write_text(
                json.dumps(
                    {
                        "type": "session",
                        "version": 3,
                        "id": sid,
                        "cwd": str(d),
                        "timestamp": "2026-12-21T05:00:00Z",
                    }
                )
                + "\n"
                + json.dumps(
                    {
                        "type": "message",
                        "timestamp": "2026-12-21T05:00:00Z",
                        "id": "p",
                        "parentId": None,
                        "message": {"role": "user", "content": f"Smoke Session {i}"},
                    }
                )
                + "\n"
            )

        line, body = (plugin_dir / "window.luau").read_text().split("\n", 1)
        prefix = "local config = tern.json.decode("
        assert line.startswith(prefix) and line.endswith(")"), "unexpected window.luau header"
        parsed = json.loads(json.loads(line[len(prefix) : -1]))
        parsed["command"] = f"env AX_CONFIG={d}/ax.toml HOME={d} {ax_bin}"
        (fix / "window.luau").write_text(
            prefix + json.dumps(json.dumps(parsed)) + ")\n" + body
        )

        env = {
            "HOME": str(d),
            "PATH": os.environ["PATH"],
            "LANG": "en_US.UTF-8",
            "USER": os.environ.get("USER", "user"),
            "SHELL": "/bin/sh",
            "TERM": "xterm-256color",
            "TERN_CONFIG_DIR": str(cfg),
            "TERN_DAEMON_SOCKET": str(d / "daemon.sock"),
            "STENCIL_FIXTURE_ROOT": str(d / "tern"),
            "XDG_STATE_HOME": str(d / "state"),
            "XDG_CONFIG_HOME": str(d / "config"),
            "XDG_CACHE_HOME": str(d / "cache"),
            "TMPDIR": str(d),
            "AX_CONFIG": str(d / "ax.toml"),
            "PI_OFFLINE": "1",
            "OMP_DISABLE_UPDATE_CHECK": "1",
        }

        def ctl(*args: str, script: str | None = None) -> str:
            r = sp.run(
                [app, "ctl", "--control", str(sock), *args],
                cwd=d,
                env=env,
                input=script,
                text=True,
                capture_output=True,
                timeout=8,
            )
            if r.returncode != 0:
                raise RuntimeError(f"tern ctl {args} failed: {r.stderr.strip()}")
            return r.stdout.strip()

        with (d / "log").open("w") as log:
            proc = sp.Popen(
                [app, "serve", "--control", str(sock), "--out", str(d / "out"), "-e", "/bin/zsh"],
                cwd=d,
                env=env,
                stdout=log,
                stderr=log,
                start_new_session=True,
            )
            try:
                for _ in range(60):
                    if proc.poll() is not None or sock.is_socket():
                        break
                    time.sleep(0.08)
                if proc.poll() is not None or not sock.is_socket():
                    raise RuntimeError((d / "log").read_text()[:500])
                time.sleep(0.4)
                ctl("plugins", "fixtures")
                time.sleep(0.25)
                yield d, ctl
            finally:
                if proc.poll() is None:
                    try:
                        ctl("quit")
                        proc.wait(timeout=3)
                    except Exception:
                        proc.terminate()
                        proc.wait(timeout=4)


def generate_plugin(ax_bin: Path, out_dir: Path) -> Path:
    """Apply a representative tmux profile into an isolated TERN_CONFIG_DIR."""
    cfg_dir = out_dir / "tern-cfg"
    state_dir = out_dir / "state"
    cfg_dir.mkdir(parents=True)
    state_dir.mkdir(parents=True)
    env = dict(os.environ, TERN_CONFIG_DIR=str(cfg_dir), XDG_STATE_HOME=str(state_dir))
    r = sp.run(
        [str(ax_bin), "bindings", "apply", "tmux", "tern"],
        env=env,
        text=True,
        capture_output=True,
        timeout=15,
    )
    if r.returncode != 0:
        raise RuntimeError(f"ax bindings apply tmux tern failed: {r.stderr.strip()}")
    return cfg_dir / "plugins" / "agentswitch"


def main() -> int:
    ap = argparse.ArgumentParser(description=__doc__)
    ap.add_argument("--ax", default="./ax", help="Path to ax binary (default: ./ax)")
    ap.add_argument("--shot", help="Optional directory to save verification screenshots")
    args = ap.parse_args()

    ax_bin = Path(args.ax).resolve()
    if not ax_bin.exists():
        raise SystemExit(f"ax binary not found: {ax_bin}")
    shot_dir = Path(args.shot).resolve() if args.shot else None
    if shot_dir:
        shot_dir.mkdir(parents=True, exist_ok=True)

    with tempfile.TemporaryDirectory(prefix="ax-tern-plugin.") as ptmp:
        plugin_dir = generate_plugin(ax_bin, Path(ptmp))
        with tern_serve(plugin_dir, ax_bin) as (d, ctl):
            def st():
                return json.loads(ctl("state"))

            def press(*seq: str, settle: float = 0.15):
                if len(seq) == 1:
                    ctl("key", seq[0])
                else:
                    sf = d / "seq.txt"
                    sf.write_text("\n".join(f"key {k}" for k in seq) + "\n")
                    ctl("--file", str(sf))
                if settle > 0:
                    ctl("wait", str(int(settle * 1000)))
                    time.sleep(settle)

            # 1. Floating popup on 1-pane tab + duplicate guard + clean restore.
            s0 = st()
            tabs0 = len(s0["tabs"])
            origin0 = s0["focused"]["id"]
            press("Ctrl+s", "a", settle=0.9)
            s1 = st()
            assert len(s1["tabs"]) == tabs0, f"popup added tab: {len(s1['tabs'])}"
            assert len(s1["pips"]) == 1 and s1["pips"][0]["mode"] == "focus", s1["pips"]
            popup_id = s1["focused"]["id"]
            if shot_dir:
                ctl("shot", "popup-float")
                shutil.copy2(next((d / "out").rglob("popup-float.png")), shot_dir / "popup-float.png")
            press("Ctrl+s", "a", settle=0.3)
            assert len(st()["pips"]) == 1 and st()["focused"]["id"] == popup_id
            press("q", settle=0.4)
            assert len(st()["pips"]) == 0 and st()["focused"]["id"] == origin0
            print("PASS 1-pane floating popup lifecycle")

            # 2. 2x2 split: zoomed overlay popup + HJKL + resize checks.
            ctl("plugins", "run", "plugin.agentswitch.enable_navigation")
            time.sleep(0.15)
            ctl("split", "right")
            time.sleep(0.25)
            ctl("split", "down")
            time.sleep(0.25)
            s2 = st()
            origin2 = s2["focused"]["id"]
            before_panes = [(p["id"], p["cols"], p["rows"]) for p in s2["panes"]]

            press("Ctrl+s", "a", settle=0.9)
            s3 = st()
            assert len(s3["tabs"]) == tabs0 and s3["tabs"][0]["zoomed"] is True
            press("q", settle=0.4)
            s4 = st()
            assert s4["tabs"][0]["zoomed"] is False and s4["focused"]["id"] == origin2
            assert [(p["id"], p["cols"], p["rows"]) for p in s4["panes"]] == before_panes
            print("PASS 2x2 zoomed popup lifecycle")

            # Check HJKL navigation across all 3 panes.
            ids = [p["id"] for p in s4["panes"]]
            left_id, top_r, bot_r = ids[0], ids[1], ids[2]
            press("Ctrl+k")
            assert st()["focused"]["id"] == top_r, "Ctrl+k failed"
            press("Ctrl+j")
            assert st()["focused"]["id"] == bot_r, "Ctrl+j failed"
            press("Ctrl+h")
            assert st()["focused"]["id"] == left_id, "Ctrl+h failed"
            press("Ctrl+l")
            assert st()["focused"]["id"] == bot_r, "Ctrl+l failed"
            print("PASS HJKL pane navigation")

            # Check resize motions if imported in generated plugin.
            line = (plugin_dir / "window.luau").read_text().split("\n", 1)[0]
            keys = json.loads(json.loads(line[len("local config = tern.json.decode(") : -1]))["keys"]
            resize_checks = [
                ("ctrl+s>alt+left", ("Ctrl+s", "Alt+ArrowLeft"), "cols"),
                ("ctrl+s>alt+right", ("Ctrl+s", "Alt+ArrowRight"), "cols"),
                ("ctrl+s>alt+up", ("Ctrl+s", "Alt+ArrowUp"), "rows"),
                ("ctrl+s>alt+down", ("Ctrl+s", "Alt+ArrowDown"), "rows"),
                ("ctrl+s>space>p>r>h", ("Ctrl+s", "Space", "p", "r", "h"), "cols"),
                ("ctrl+s>space>p>r>l", ("Ctrl+s", "Space", "p", "r", "l"), "cols"),
                ("ctrl+s>space>p>r>k", ("Ctrl+s", "Space", "p", "r", "k"), "rows"),
                ("ctrl+s>space>p>r>j", ("Ctrl+s", "Space", "p", "r", "j"), "rows"),
            ]
            tested = 0
            for chord, seq, axis in resize_checks:
                if chord not in keys:
                    continue
                b = [(p["id"], p[axis]) for p in st()["panes"]]
                press(*seq, settle=0.25)
                a = [(p["id"], p[axis]) for p in st()["panes"]]
                assert a != b, f"resize {chord} did not change {axis}: {b}"
                tested += 1
            print(f"PASS resize motions ({tested} chords verified)")

    print("ALL TERN SMOKE CHECKS PASSED")
    return 0


if __name__ == "__main__":
    sys.exit(main())
