#!/usr/bin/env python3
"""Private offline direct-OMP vs AX-managed terminal parity check.

Reuses scripts/omp-zoom-smoke.py's isolated offline loopback SSE provider,
sandbox, and private tmux lifecycle to verify that inside a real OMP chat:
  - actual terminal SGR mouse press+drag+release over a model reply copies the
    exact same text via a private tmux server as direct OMP (single-line and
    wrapped multi-row),
  - an unsubmitted composer draft stays unchanged and editable,
  - private tmux runs with set-clipboard off and zero system clipboard access,
  - private tmux/broker shutdown leaves zero proven private descendants.

Usage:
  python3 scripts/omp-terminal-parity.py [--ax PATH] [--check-prereqs] [--require-prereqs]
"""

from __future__ import annotations

import argparse
import errno
import http.server
import importlib.util
import json
import os
from pathlib import Path
import shlex
import shutil
import signal
import socket
import subprocess as sp
import sys
import tempfile
import threading
import time

try:
    import fcntl
    import pty
    import termios
except ImportError:
    fcntl = pty = termios = None

SKIP_EXIT_CODE = 77
SCRIPT_DIR = Path(__file__).resolve().parent
CLIPBOARD_TOOLS = ("pbcopy", "pbpaste", "xclip", "xsel", "wl-copy", "wl-paste")


def check_prerequisites():
    if sys.version_info < (3, 11):
        return False, f"Python 3.11+ required (found {sys.version_info.major}.{sys.version_info.minor})"
    if os.name != "posix" or pty is None or termios is None or fcntl is None:
        return False, "POSIX PTY/flock support unavailable on this platform"
    missing = [name for name in ("omp", "tmux") if not shutil.which(name)]
    if missing:
        return False, "missing prerequisite(s): " + ", ".join(missing)
    try:
        r = sp.run([shutil.which("tmux"), "-V"], stdin=sp.DEVNULL, capture_output=True, text=True, timeout=5)
        if r.returncode != 0:
            return False, f"tmux unavailable ({r.stderr.strip() or r.returncode})"
    except OSError as exc:
        return False, f"tmux cannot execute ({exc})"
    try:
        with socket.socket(socket.AF_INET, socket.SOCK_STREAM) as probe:
            probe.bind(("127.0.0.1", 0))
    except OSError as exc:
        return False, f"loopback bind unavailable ({exc})"
    return True, ""


def load_omp_zoom_module():
    prev = sys.dont_write_bytecode
    sys.dont_write_bytecode = True
    try:
        smoke_path = SCRIPT_DIR / "omp-zoom-smoke.py"
        spec = importlib.util.spec_from_file_location("ax_omp_zoom_smoke", smoke_path)
        if spec is None or spec.loader is None:
            raise RuntimeError(f"failed to load {smoke_path}")
        mod = importlib.util.module_from_spec(spec)
        spec.loader.exec_module(mod)
        return mod
    finally:
        sys.dont_write_bytecode = prev


def harden_sandbox(root: Path, env: dict[str, str]):
    # Replace bin/omp with an exec wrapper holding an inherited kernel flock
    # per launch so post-shutdown descendant checks have kernel provenance
    # without ever reading or signalling PIDs from files.
    omp_exe = shutil.which("omp")
    assert omp_exe, "omp missing after prerequisite check"
    locks_dir = root / "locks"
    locks_dir.mkdir(mode=0o700, exist_ok=True)
    omp_wrapper = root / "bin" / "omp"
    wrapper_code = (
        "import fcntl, os, sys, tempfile; "
        f"fd, _ = tempfile.mkstemp(prefix=os.environ.get('AX_PARITY_SIDE', 'omp') + '-', suffix='.lock', dir={str(locks_dir)!r}); "
        "fcntl.flock(fd, fcntl.LOCK_EX | fcntl.LOCK_NB); "
        "os.set_inheritable(fd, True); "
        f"open({str(root / 'omp-launches')!r}, 'a').write('1\\n'); "
        f"os.execv({omp_exe!r}, [{omp_exe!r}, *sys.argv[1:]])"
    )
    omp_wrapper.write_text(
        f"#!/bin/sh\nexec {shlex.quote(sys.executable)} -B -c {shlex.quote(wrapper_code)} \"$@\"\n"
    )
    omp_wrapper.chmod(0o700)

    # Disable background ngram/prediction writers in the synthetic sandbox so
    # composer drafts stay deterministic and no async writer recreates $HOME
    # during temp-directory cleanup.
    cfg_path = root / ".omp" / "agent" / "config.yml"
    cfg_path.write_text(
        cfg_path.read_text()
        + "spelling:\n  autocomplete: off\ncomposer:\n  predictions: false\n"
    )

    trip_dir = root / "clip-tripwire"
    trip_dir.mkdir(mode=0o700, exist_ok=True)
    trip_log = root / "clipboard-tripwire.log"
    for tool in CLIPBOARD_TOOLS:
        shim = trip_dir / tool
        shim.write_text(f"#!/bin/sh\necho {shlex.quote(tool)} >> {shlex.quote(str(trip_log))}\nexit 1\n")
        shim.chmod(0o700)
    env["PATH"] = f"{trip_dir}:{env['PATH']}"
    return env, locks_dir, trip_log


def find_span(capture: str, needle: str):
    for row, line in enumerate(capture.splitlines(), 1):
        idx = line.find(needle)
        if idx >= 0:
            return row, idx + 1, idx + len(needle)
    raise AssertionError(f"missing {needle!r} in capture:\n{capture}")


def drag_copy(oz, master: int, tm, target: str, x1: int, y1: int, x2: int, y2: int) -> str:
    tm("delete-buffer", check=False)
    os.write(master, f"\x1b[<0;{x1};{y1}M".encode())
    time.sleep(0.03)
    os.write(master, f"\x1b[<32;{x1 + (x2 - x1) // 2};{y1}M".encode())
    time.sleep(0.02)
    if y2 != y1:
        os.write(master, f"\x1b[<32;{x1};{y2}M".encode())
        time.sleep(0.02)
    os.write(master, f"\x1b[<32;{x2};{y2}M".encode())
    oz.wait(f"{target} copy-mode on", lambda: tm("display-message", "-p", "-t", target, "#{pane_in_mode}").strip() == "1", seconds=5)
    os.write(master, f"\x1b[<0;{x2};{y2}m".encode())
    oz.wait(f"{target} copy-mode off", lambda: tm("display-message", "-p", "-t", target, "#{pane_in_mode}").strip() == "0", seconds=5)
    return tm("show-buffer")


def exercise_side(oz, label: str, env: dict[str, str], root: Path, cmd_str: str, server, trip_log: Path):
    sock = root / f"tm-{label}.sock"
    target = f"{label}:0.0"
    with oz.private_tmux(
        env, root, sock, label, cmd_str, 120, 37,
        set_clipboard_off=True, enable_mouse=True, capture_raw=True,
    ) as (master, tm, raw_out, raw_lock):
        # find_span returns inclusive endpoints. tmux otherwise picks inclusive
        # (vi) or exclusive (emacs) mouse selection from the caller's EDITOR.
        tm("set-window-option", "-t", target, "mode-keys", "vi")
        flags = lambda: tm("display-message", "-p", "-t", target, "#{mouse_any_flag}:#{mouse_sgr_flag}:#{pane_in_mode}").strip()
        oz.wait(f"{label} prompt ready", lambda: "test-stream" in tm("capture-pane", "-p", "-t", target), seconds=20)
        assert flags() == "0:0:0", f"{label}: unexpected initial flags: {flags()!r}"

        req_before = len(server.requests)
        tm("send-keys", "-t", target, "-l", "hello parity selection")
        tm("send-keys", "-t", target, "Enter")
        oz.wait(f"{label} reply", lambda: "END_TOK" in tm("capture-pane", "-p", "-t", target), seconds=20)
        assert len(server.requests) == req_before + 1, f"{label}: unexpected requests: {server.requests}"

        draft = "PARITY_DRAFT_731"
        tm("send-keys", "-t", target, "-l", draft)
        oz.wait(f"{label} draft", lambda: draft in tm("capture-pane", "-p", "-t", target), seconds=10)
        assert len(server.requests) == req_before + 1
        assert flags() == "0:0:0", f"{label}: mouse flags after reply+draft: {flags()!r}"

        cap = tm("capture-pane", "-p", "-t", target)
        phrase = "styled item with token_05 and bold_05"
        r1, c1, c2 = find_span(cap, phrase)
        single = drag_copy(oz, master, tm, target, c1, r1, c2, r1)
        assert single == phrase, f"{label}: expected {phrase!r}, copied {single!r}"

        wr1, wc1, _ = find_span(cap, "START_TOK")
        wr2, _, wc2 = find_span(cap, "END_PARA")
        assert wr2 > wr1, f"{label}: expected wrapped paragraph across rows ({wr1}..{wr2})"
        # Separate the two drags. tmux can otherwise queue DoubleClick1Pane
        # and re-enter copy mode after the second release.
        time.sleep(0.35)
        wrapped = drag_copy(oz, master, tm, target, wc1, wr1, wc2, wr2)
        assert "START_TOK" in wrapped and "END_PARA" in wrapped, f"{label}: wrapped copy missing markers: {wrapped!r}"

        cap_after = tm("capture-pane", "-p", "-t", target)
        assert draft in cap_after, f"{label}: draft lost after drag:\n{cap_after}"
        assert len(server.requests) == req_before + 1, f"{label}: drag triggered submission: {server.requests}"
        assert flags() == "0:0:0", f"{label}: flags after drag: {flags()!r}"

        tm("send-keys", "-t", target, "-l", "_INTACT")
        oz.wait(f"{label} draft editable", lambda: (draft + "_INTACT") in tm("capture-pane", "-p", "-t", target), seconds=8)
        assert len(server.requests) == req_before + 1

        with raw_lock:
            assert b"\x1b]52;" not in raw_out, f"{label}: leaked OSC 52 despite set-clipboard off"
        if trip_log.exists() and trip_log.read_text().strip():
            raise AssertionError(f"{label}: system clipboard tool invoked: {trip_log.read_text().strip()}")
        return single, wrapped, flags()


def shutdown_private_omp_daemon(root: Path):
    """Shut down OMP's private per-sandbox worker daemon over its private Unix socket."""
    daemon_dir = root / ".omp" / "run" / "daemon"
    sock_path = daemon_dir / "daemon.sock"
    token_path = daemon_dir / "token"
    if not sock_path.is_socket() or not token_path.is_file():
        return
    token = token_path.read_text().strip()
    if not token:
        return
    try:
        with socket.socket(socket.AF_UNIX, socket.SOCK_STREAM) as s:
            s.settimeout(2.0)
            s.connect(str(sock_path))
            with s.makefile("rwb", buffering=0) as f:
                hello = json.dumps({"v": 1, "token": token, "client": {"pid": os.getpid(), "build": "0", "exe": []}}) + "\n"
                f.write(hello.encode())
                f.readline()
                f.write((json.dumps({"id": "1", "op": "shutdown"}) + "\n").encode())
                f.readline()
    except OSError:
        return


def assert_private_shutdown_clean(
    oz, env: dict[str, str], root: Path, ax_bin: Path, sid: str | None, locks_dir: Path, expect_both: bool,
):
    if sid:
        oz.wait(
            "ax managed session stopped",
            lambda: (info := json.loads(oz.run_cmd(env, root / "project", str(ax_bin), "inspect", sid, "--json", check=False) or "{}"))
            and not info.get("managed")
            and info.get("state") != "live",
            seconds=6,
        )

    lock_files = sorted(locks_dir.glob("*.lock"))
    if expect_both:
        sides = {p.name.split("-", 1)[0] for p in lock_files}
        assert len(lock_files) == 2 and sides == {"direct", "ax"}, (
            f"expected direct+ax private omp lockfiles, got {[p.name for p in lock_files]}"
        )
    deadline = time.monotonic() + 6.0
    held = list(lock_files)
    while held and time.monotonic() < deadline:
        still_held = []
        for path in held:
            fd = os.open(path, os.O_RDWR)
            try:
                fcntl.flock(fd, fcntl.LOCK_EX | fcntl.LOCK_NB)
                fcntl.flock(fd, fcntl.LOCK_UN)
            except OSError as exc:
                if exc.errno in (errno.EAGAIN, errno.EACCES):
                    still_held.append(path)
                else:
                    raise
            finally:
                os.close(fd)
        held = still_held
        if held:
            time.sleep(0.05)
    assert not held, f"proven private omp descendant(s) leaked after shutdown: {[p.name for p in held]}"

    live_socks = []
    for p in root.rglob("*"):
        if not p.is_socket():
            continue
        with socket.socket(socket.AF_UNIX, socket.SOCK_STREAM) as probe:
            try:
                probe.connect(str(p))
            except OSError:
                continue
            live_socks.append(p)
    assert not live_socks, f"live private socket(s) leaked after shutdown: {live_socks}"


def main():
    parser = argparse.ArgumentParser(description="Private offline direct-OMP vs AX-managed terminal parity check")
    parser.add_argument("--ax", default="./ax", help="Path to ax binary (default: ./ax)")
    parser.add_argument("--check-prereqs", action="store_true", help=f"Check prerequisites only (exit 0 if ready, {SKIP_EXIT_CODE} if skipped)")
    parser.add_argument("--require-prereqs", action="store_true", help="Exit 1 instead of skipping when prerequisites are missing")
    args = parser.parse_args()

    ok, reason = check_prerequisites()
    if not ok:
        if args.check_prereqs:
            print(f"SKIP [omp-terminal-parity]: {reason}", flush=True)
            sys.exit(SKIP_EXIT_CODE)
        if args.require_prereqs:
            print(f"FAIL [omp-terminal-parity]: {reason}", file=sys.stderr, flush=True)
            sys.exit(1)
        print(f"SKIP [omp-terminal-parity]: {reason}", flush=True)
        sys.exit(0)
    if args.check_prereqs:
        sys.exit(0)

    ax_bin = Path(args.ax).resolve()
    if not ax_bin.is_file():
        raise SystemExit(f"ax binary not found: {ax_bin}")

    oz = load_omp_zoom_module()
    signal.signal(signal.SIGTERM, lambda s, _: (_ for _ in ()).throw(KeyboardInterrupt(f"signal {s}")))
    signal.signal(signal.SIGINT, lambda s, _: (_ for _ in ()).throw(KeyboardInterrupt(f"signal {s}")))

    with tempfile.TemporaryDirectory(dir="/tmp", prefix="ax-omp-parity-") as tmp, \
            http.server.ThreadingHTTPServer(("127.0.0.1", 0), oz.LoopbackHandler) as server:
        server.requests = []
        threading.Thread(target=server.serve_forever, daemon=True).start()
        root = Path(tmp).resolve()
        env, locks_dir, trip_log = harden_sandbox(root, oz.setup_sandbox(root, ax_bin, server.server_port))
        sid = None
        completed = False
        try:
            print("[omp-parity] running direct native OMP in private tmux...", flush=True)
            direct_cmd = shlex.join(["omp", "--offline", "--no-tools", "--no-lsp", "--model", "loopback/test-stream"])
            d_single, d_wrapped, d_flags = exercise_side(
                oz, "direct", dict(env, AX_PARITY_SIDE="direct"), root, direct_cmd, server, trip_log,
            )

            print("[omp-parity] running AX-managed OMP in private tmux...", flush=True)
            ax_env = dict(env, AX_PARITY_SIDE="ax")
            with oz.managed_omp_session(ax_env, root, ax_bin) as (sid, run_id):
                a_single, a_wrapped, a_flags = exercise_side(
                    oz, "ax", ax_env, root, shlex.join([str(ax_bin), "__ax_view", sid, run_id]), server, trip_log,
                )

                assert d_flags == a_flags == "0:0:0", (d_flags, a_flags)
                assert d_single == a_single, f"single-line copy mismatch: direct={d_single!r} ax={a_single!r}"
                assert d_wrapped == a_wrapped, f"wrapped copy mismatch: direct={d_wrapped!r} ax={a_wrapped!r}"
                oz.assert_single_omp(env, root, ax_bin, sid, run_id, 2)
            completed = True
        finally:
            shutdown_private_omp_daemon(root)
            server.shutdown()
            assert_private_shutdown_clean(oz, env, root, ax_bin, sid, locks_dir, expect_both=completed)
        print(
            "[omp-parity] PASS (direct == AX mouse drag copy: single-line & wrapped reply, "
            "draft unchanged, set-clipboard off, zero system clipboard access, clean shutdown)",
            flush=True,
        )


if __name__ == "__main__":
    main()
