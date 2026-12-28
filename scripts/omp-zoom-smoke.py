#!/usr/bin/env python3
"""Private offline OMP zoom/resize regression smoke test for AgentSwitch.

Usage:
  python3 scripts/omp-zoom-smoke.py [--ax PATH] [--skip-rex] [--skip-tern] [--shot DIR]

Requirements:
  Python 3.11+, tmux, omp (and optionally rex, tern).
  Uses a 100% isolated temp HOME/XDG/AX_CONFIG and a private loopback SSE
  provider. Never touches user settings, live mux servers, or real accounts.
"""

from __future__ import annotations

import argparse
import contextlib
import fcntl
import http.server
import json
import os
from pathlib import Path
import pty
import re
import select
import shlex
import shutil
import signal
import subprocess as sp
import sys
import tempfile
import termios
import threading
import time


ANSI_SGR_COLOR_RE = re.compile(r"\x1b\[[0-9;]*(?:38|48|3[0-7]|9[0-7])[0-9;]*m")
OMP_ID_RE = re.compile(r"[0-9a-f]{8}(?:-[0-9a-f]{4}){3}-[0-9a-f]{12}")


def wait(label, probe, seconds=15.0, step=0.08):
    deadline = time.monotonic() + seconds
    while time.monotonic() < deadline:
        res = probe()
        if res:
            return res
        time.sleep(step)
    raise AssertionError(f"timeout waiting for: {label}")


class LoopbackHandler(http.server.BaseHTTPRequestHandler):
    def log_message(self, *args):
        pass

    def do_POST(self):
        length = int(self.headers.get("Content-Length", "0"))
        body = json.loads(self.rfile.read(length)) if length else {}
        msgs = body.get("messages", [])
        content = msgs[-1].get("content", "") if msgs else ""
        if isinstance(content, list):
            content = "".join(x.get("text", "") for x in content if x.get("type") == "text")

        self.send_response(200)
        self.send_header("Content-Type", "text/event-stream")
        self.end_headers()

        def send_reply(text: str, step: int = 400, delay: float = 0.0):
            for i in range(0, len(text), step):
                chunk = {
                    "id": "local",
                    "model": "test-stream",
                    "object": "chat.completion.chunk",
                    "created": int(time.time()),
                    "choices": [
                        {
                            "index": 0,
                            "delta": {"role": "assistant", "content": text[i : i + step]},
                            "finish_reason": None,
                        }
                    ],
                }
                self.wfile.write(b"data: " + json.dumps(chunk).encode() + b"\n\n")
                self.wfile.flush()
                if delay > 0:
                    time.sleep(delay)
            end_chunk = {
                "id": "local",
                "model": "test-stream",
                "object": "chat.completion.chunk",
                "created": int(time.time()),
                "choices": [{"index": 0, "delta": {}, "finish_reason": "stop"}],
            }
            self.wfile.write(b"data: " + json.dumps(end_chunk).encode() + b"\n\n")
            self.wfile.write(b"data: [DONE]\n\n")
            self.wfile.flush()

        # Answer OMP's internal background probes without counting them as user turns.
        if "What is 17 times 23?" in content:
            send_reply("391")
            return
        if "<title-request>" in content:
            send_reply("<title/>")
            return
        if "<composer-prediction>" in content:
            send_reply("NO_PREDICTION")
            return
        if content.startswith("<user>\n"):
            send_reply("OK")
            return

        self.server.requests.append(content)

        lines = [
            "### Zoom Fit Reply",
            "",
            "START_TOK " + "alpha beta gamma delta epsilon " * 7 + "END_PARA",
            "",
            "```go",
            'func ResizeViewport(cols, rows uint16) string { return fmt.Sprintf("%dx%d", cols, rows) }',
            "```",
            "",
        ]
        for i in range(1, 18):
            lines.append(
                f"- Row {i:02d}: styled item with `token_{i:02d}` and **bold_{i:02d}** for reflow."
            )
        lines.extend(["", f"END_TOK_{len(self.server.requests)}"])
        reply = "\n".join(lines)

        slow = "SLOW_STREAM" in content
        send_reply(reply, step=24 if slow else 400, delay=0.015 if slow else 0.001)


def setup_sandbox(root: Path, ax_bin: Path, port: int) -> dict:
    omp_exe = shutil.which("omp")
    if not omp_exe:
        raise SystemExit("missing prerequisite: omp")
    if not shutil.which("tmux"):
        raise SystemExit("missing prerequisite: tmux")

    (root / "project").mkdir(parents=True, exist_ok=True)
    bin_dir = root / "bin"
    bin_dir.mkdir(exist_ok=True)
    (bin_dir / "ax").symlink_to(ax_bin)

    # Wrap omp to record every real process launch PID (verifying single AX PTY / PID).
    omp_wrapper = bin_dir / "omp"
    omp_wrapper.write_text(
        f'#!/bin/sh\necho $$ >> "{root / "omp-launches"}"\nexec {shlex.quote(omp_exe)} "$@"\n'
    )
    omp_wrapper.chmod(0o700)

    agent = root / ".omp" / "agent"
    agent.mkdir(parents=True, exist_ok=True)
    models = {
        "providers": {
            "loopback": {
                "baseUrl": f"http://127.0.0.1:{port}/v1",
                "api": "openai-completions",
                "apiKey": "loopback",
                "models": [
                    {
                        "id": "test-stream",
                        "name": "test-stream",
                        "contextWindow": 128000,
                        "maxTokens": 4096,
                    }
                ],
            }
        }
    }
    (agent / "models.json").write_text(json.dumps(models))
    (agent / "config.yml").write_text(
        "setupVersion: 99\n"
        "startup:\n"
        "  setupWizard: false\n"
        "  checkUpdate: false\n"
        "  changelogMode: hidden\n"
        "modelRoles:\n"
        "  default: loopback/test-stream\n"
        "defaultThinkingLevel: off\n"
        "lastChangelogVersion: 19.8.14\n"
    )
    (root / "ax.toml").write_text(
        'offline=true\nauto_update=false\nauto_stores=true\ndefault_location="all"\nmux="none"\n'
    )

    # Never inherit a caller's AX run, mux sockets or harness store overrides.
    env = dict(
        HOME=str(root),
        USER=os.environ.get("USER", "test"),
        SHELL="/bin/sh",
        PATH=f"{bin_dir}:{os.environ['PATH']}",
        LANG="en_US.UTF-8",
        LC_ALL="en_US.UTF-8",
        TERM="xterm-256color",
        TMPDIR=str(root),
        TMUX_TMPDIR=str(root),
        PI_OFFLINE="1",
        OMP_DAEMON_IDLE_GRACE_MS="250",
        OMP_DAEMON_RESUME_LEASE_GRACE_MS="250",
        NO_UPDATE_NOTIFIER="1",
        AX_CONFIG=str(root / "ax.toml"),
    )
    for key in ("CONFIG_HOME", "CACHE_HOME", "STATE_HOME", "DATA_HOME", "RUNTIME_DIR"):
        (root / key).mkdir(mode=0o700, exist_ok=True)
        env["XDG_" + key] = str(root / key)
    return env


def run_cmd(env, cwd, *args, check=True, timeout=15):
    r = sp.run(args, cwd=cwd, env=env, stdin=sp.DEVNULL, capture_output=True, text=True, timeout=timeout)
    if check and r.returncode != 0:
        raise AssertionError(f"cmd failed ({r.returncode}): {args}\nstdout={r.stdout[-500:]}\nstderr={r.stderr[-500:]}")
    return r.stdout


def stop_private_omp(env, root: Path, ax_bin: Path, sid, run_id):
    project = root / "project"

    def supervisors():
        raw = run_cmd(env, project, str(ax_bin), "supervisor", "status", "--json")
        return json.loads(raw)["supervisors"]

    # Census can omit a busy supervisor. Its exclusive Session claim lasts
    # through process-group exit (internal/live/claim.go), even without a reply.
    claims = root / "STATE_HOME" / "ax" / "claims"

    def held_claims():
        held = set()
        if not claims.exists() and sid is None:
            return held
        for path in claims.iterdir():
            with path.open("rb") as f:
                try:
                    fcntl.flock(f, fcntl.LOCK_SH | fcntl.LOCK_NB)
                except BlockingIOError:
                    held.add(path.name)
        return held

    # Also allow an interrupted launcher to publish before we know its ID.
    deadline = time.monotonic() + 6
    rows = supervisors()
    while not rows and time.monotonic() < deadline:
        time.sleep(0.1)
        rows = supervisors()
    if not rows:
        if held := held_claims():
            raise RuntimeError(f"private AX claims still held without supervisor status: {held}")
        return
    if len(rows) != 1:
        raise RuntimeError(f"unexpected private AX supervisors: {rows}")
    row = rows[0]
    owner = row.get("session_id")
    if (row.get("harness") != "omp" or row.get("dir") != str(project)
            or not OMP_ID_RE.fullmatch(owner or "") or not row.get("run_id")
            or (sid and owner != sid) or (run_id and row["run_id"] != run_id)
            or held_claims() != {owner}):
        raise RuntimeError(f"unexpected private OMP owner: {row}")
    run_cmd(env, project, str(ax_bin), "kill", owner)
    wait(f"private OMP supervisor {owner} stopped", lambda: not supervisors() and not held_claims(), seconds=6)


@contextlib.contextmanager
def managed_omp_session(env, root: Path, ax_bin: Path):
    project = root / "project"
    if env.get("XDG_STATE_HOME") != str(root / "STATE_HOME") or env.get("AX_CONFIG") != str(root / "ax.toml"):
        raise RuntimeError("refusing to launch OMP outside the private AX sandbox")
    sid = run_id = None
    try:
        out = run_cmd(
            env, project, str(ax_bin), "new", "--detach", "--dir", str(project), "--json",
            "omp", "--", "--offline", "--no-tools", "--no-lsp", "--model", "loopback/test-stream",
        )
        launch_id = json.loads(out)["id"]
        if not isinstance(launch_id, str) or not OMP_ID_RE.fullmatch(launch_id):
            raise ValueError(f"invalid OMP Session ID: {launch_id!r}")
        sid = launch_id

        def ready():
            info = json.loads(run_cmd(env, project, str(ax_bin), "inspect", sid, "--json"))
            return info.get("managed") and info.get("run_id")

        run_id = wait("managed omp inspect", ready, seconds=15)
        yield sid, run_id
    finally:
        stop_private_omp(env, root, ax_bin, sid, run_id)


def assert_single_omp(env, root: Path, ax_bin: Path, sid: str, run_id: str, expected_launches: int):
    project = root / "project"
    launches = [l.strip() for l in (root / "omp-launches").read_text().splitlines() if l.strip()]
    assert len(launches) == expected_launches, f"expected {expected_launches} omp launch(es), got {launches}"
    info = json.loads(run_cmd(env, project, str(ax_bin), "inspect", sid, "--json"))
    assert info.get("managed") and info.get("run_id") == run_id, f"managed run changed: {info}"


@contextlib.contextmanager
def private_tmux(
    env,
    root: Path,
    sock: Path,
    name: str,
    cmd_str: str,
    cols: int,
    rows: int,
    *,
    set_clipboard_off: bool = False,
    enable_mouse: bool = False,
    capture_raw: bool = False,
):
    master, slave = pty.openpty()
    termios.tcsetwinsize(slave, (rows, cols))
    login = "import os,sys; os.login_tty(0); os.execvp(sys.argv[1], sys.argv[1:])"
    proc = sp.Popen(
        [
            sys.executable,
            "-c",
            login,
            "tmux",
            "-S",
            str(sock),
            "-f",
            "/dev/null",
            "new-session",
            "-s",
            name,
            cmd_str,
        ],
        stdin=slave,
        stdout=slave,
        stderr=slave,
        env=env,
        cwd=root / "project",
    )
    os.close(slave)

    raw_out = bytearray()
    raw_lock = threading.Lock()
    stop = threading.Event()

    def drain():
        while not stop.is_set():
            rr, _, _ = select.select([master], [], [], 0.05)
            if rr:
                try:
                    data = os.read(master, 65536)
                    if not data:
                        break
                    if capture_raw:
                        with raw_lock:
                            raw_out.extend(data)
                except OSError:
                    break

    t = threading.Thread(target=drain, daemon=True)
    t.start()

    def tm(*args, check=True):
        return run_cmd(env, root / "project", "tmux", "-S", str(sock), *args, check=check)

    try:
        wait(f"tmux {name} socket", lambda: sock.is_socket() and tm("list-panes", "-t", name, check=False))
        tm("set-option", "-g", "focus-events", "on")
        if set_clipboard_off:
            tm("set-option", "-g", "set-clipboard", "off")
            clip_opt = tm("show-options", "-gv", "set-clipboard").strip()
            assert clip_opt == "off", f"{name}: expected set-clipboard=off, got {clip_opt!r}"
        if enable_mouse:
            tm("set-option", "-g", "mouse", "on")
        if capture_raw:
            yield master, tm, raw_out, raw_lock
        else:
            yield master, tm
    finally:
        stop.set()
        tm("kill-server", check=False)
        if proc.poll() is None:
            proc.terminate()
        try:
            proc.wait(timeout=4)
        except sp.TimeoutExpired:
            proc.kill()
            proc.wait(timeout=2)
        t.join(timeout=1)
        os.close(master)
        deadline = time.monotonic() + 3.0
        while time.monotonic() < deadline:
            r = sp.run(
                ["tmux", "-S", str(sock), "list-sessions"],
                cwd=root / "project",
                env=env,
                stdin=sp.DEVNULL,
                capture_output=True,
                text=True,
                timeout=3,
            )
            if r.returncode != 0:
                break
            time.sleep(0.05)
        else:
            raise AssertionError(f"private tmux server {sock} still alive after kill-server")
        with contextlib.suppress(OSError):
            sock.unlink()


@contextlib.contextmanager
def tmux_viewer(env, root: Path, sock: Path, name: str, ax_bin: Path, sid: str, run_id: str, cols: int, rows: int):
    cmd_str = shlex.join([str(ax_bin), "__ax_view", sid, run_id])
    with private_tmux(env, root, sock, name, cmd_str, cols, rows) as pair:
        yield pair


def status_line_width(capture_text: str) -> int:
    for line in reversed(capture_text.splitlines()):
        if "test-stream" in line:
            return len(line.rstrip())
    return -1


def check_tmux_matrix(env, root: Path, ax_bin: Path, server, sid: str, run_id: str):
    print("[tmux] starting primary (160x48)...", flush=True)
    sock_a = root / "tm-a.sock"
    sock_b = root / "tm-b.sock"

    with tmux_viewer(env, root, sock_a, "a", ax_bin, sid, run_id, 160, 48) as (master_a, tm_a):
        wait("omp prompt ready", lambda: "test-stream" in tm_a("capture-pane", "-p", "-t", "a:0.0"), seconds=20)
        tm_a("send-keys", "-t", "a:0.0", "-l", "hello zoom fit")
        tm_a("send-keys", "-t", "a:0.0", "Enter")
        wait("omp first reply", lambda: "END_TOK" in tm_a("capture-pane", "-p", "-t", "a:0.0"), seconds=20)
        assert len(server.requests) == 1, f"unexpected requests: {server.requests}"

        draft = "BEFORE_STREAM"
        tm_a("send-keys", "-t", "a:0.0", "-l", draft)
        wait("draft visible", lambda: draft in tm_a("capture-pane", "-p", "-t", "a:0.0"))

        def assert_fit(label: str, tm, target: str, want_cols: int, want_draft: str):
            def settled():
                cap = tm("capture-pane", "-p", "-t", target)
                w = status_line_width(cap)
                if want_draft and want_draft not in cap:
                    return None
                if w != want_cols:
                    return None
                return cap

            cap = wait(f"{label} fit {want_cols} cols", settled, seconds=8)
            styled = tm("capture-pane", "-p", "-e", "-t", target)
            assert ANSI_SGR_COLOR_RE.search(styled), f"{label}: lost native SGR styling"
            return cap

        # 1. Quiet shrink/grow steps (simulating Cmd++ / Cmd+-).
        assert_fit("init-160x48", tm_a, "a:0.0", 160, draft)
        for cols, rows in [(100, 32), (70, 22), (160, 48)]:
            termios.tcsetwinsize(master_a, (rows, cols))
            assert_fit(f"step-{cols}x{rows}", tm_a, "a:0.0", cols, draft)

        # 2. Rapid burst shrink: latest geometry (72x22) must win cleanly without auto-typing.
        for cols, rows in [(144, 44), (120, 36), (96, 28), (72, 22)]:
            termios.tcsetwinsize(master_a, (rows, cols))
            time.sleep(0.02)
        assert_fit("rapid-burst-72x22", tm_a, "a:0.0", 72, draft)
        assert len(server.requests) == 1, f"quiet resizes auto-typed: {server.requests}"
        assert_single_omp(env, root, ax_bin, sid, run_id, 1)

        # 3. Mid-stream resize: submit SLOW_STREAM (with draft prefix) and resize while streaming.
        tm_a("send-keys", "-t", "a:0.0", "-l", " SLOW_STREAM")
        tm_a("send-keys", "-t", "a:0.0", "Enter")
        wait("second request started", lambda: len(server.requests) == 2, seconds=10)
        for cols, rows in [(110, 34), (140, 42)]:
            time.sleep(0.12)
            termios.tcsetwinsize(master_a, (rows, cols))
        wait("slow stream finished", lambda: status_line_width(tm_a("capture-pane", "-p", "-t", "a:0.0")) == 140, seconds=15)
        draft = "ZOOM_DRAFT_42"
        tm_a("send-keys", "-t", "a:0.0", "-l", draft)
        assert_fit("post-stream-140x42", tm_a, "a:0.0", 140, draft)
        assert len(server.requests) == 2, f"mid-stream resizes auto-typed: {server.requests}"

        # 4. Focus changes alone must not re-layout the same OMP run.
        with tmux_viewer(env, root, sock_b, "b", ax_bin, sid, run_id, 100, 32) as (master_b, tm_b):
            wait("passive viewer joined", lambda: draft in tm_b("capture-pane", "-p", "-t", "b:0.0"), seconds=10)
            # Independent tmux servers can both initially report focus.
            os.write(master_b, b"\x1b[O")
            os.write(master_a, b"\x1b[I")
            assert_fit("primary-reassert-140x42", tm_a, "a:0.0", 140, draft)

            # Resize passive viewer B in background -> MUST NOT drive physical PTY.
            termios.tcsetwinsize(master_b, (24, 84))
            time.sleep(0.6)
            cap_a = tm_a("capture-pane", "-p", "-t", "a:0.0")
            assert status_line_width(cap_a) == 140, (
                f"background passive resize drove physical PTY: width={status_line_width(cap_a)}"
            )
            assert draft in tm_b("capture-pane", "-p", "-t", "b:0.0"), "passive viewport lost draft on resize"

            def layout(tm, target):
                lines = tm("capture-pane", "-p", "-t", target).splitlines()
                return [(i, len(line.rstrip())) for i, line in enumerate(lines) if draft in line]

            # Watch both views while focus is away, not just after returning.
            # An unwanted shrink followed by a grow would pass a final-size check.
            positions = layout(tm_a, "a:0.0"), layout(tm_b, "b:0.0")
            assert all(len(pos) == 1 for pos in positions), positions
            for outgoing, incoming in [(master_a, master_b), (master_b, master_a)] * 3:
                os.write(outgoing, b"\x1b[O")
                os.write(incoming, b"\x1b[I")
                deadline = time.monotonic() + 0.25
                while time.monotonic() < deadline:
                    cap = tm_a("capture-pane", "-p", "-t", "a:0.0")
                    assert status_line_width(cap) == 140, "focus changed the OMP grid"
                    current = layout(tm_a, "a:0.0"), layout(tm_b, "b:0.0")
                    assert current == positions, f"focus moved the draft: {positions} -> {current}"

            # A real zoom in the newly focused terminal should fit it even
            # before typing. The focus event itself must not have done so.
            os.write(master_a, b"\x1b[O")
            os.write(master_b, b"\x1b[I")
            time.sleep(0.25)
            assert status_line_width(tm_a("capture-pane", "-p", "-t", "a:0.0")) == 140
            termios.tcsetwinsize(master_b, (30, 104))
            assert_fit("focused-zoom-b", tm_b, "b:0.0", 104, draft)
            wait("focused zoom visible in A", lambda: status_line_width(tm_a("capture-pane", "-p", "-t", "a:0.0")) == 104)
            os.write(master_b, b"\x1b[O")
            os.write(master_a, b"\x1b[I")
            time.sleep(0.25)
            assert status_line_width(tm_a("capture-pane", "-p", "-t", "a:0.0")) == 104
            termios.tcsetwinsize(master_a, (43, 141))
            assert_fit("focused-zoom-a", tm_a, "a:0.0", 141, draft)
            termios.tcsetwinsize(master_a, (42, 140))
            assert_fit("restore-a", tm_a, "a:0.0", 140, draft)
            termios.tcsetwinsize(master_b, (24, 84))
            wait("restore B viewport", lambda: tm_b("display-message", "-p", "#{pane_width}").strip() == "84")

            # Real input still takes over the grid, without submitting the draft.
            tm_b("send-keys", "-t", "b:0.0", "-l", "x")
            assert_fit("input-b-84x24", tm_b, "b:0.0", 84, draft + "x")
            tm_a("send-keys", "-t", "a:0.0", "BSpace")
            wait("edit reaches the original draft", lambda: draft + "x" not in tm_a("capture-pane", "-p", "-t", "a:0.0"))
            assert_fit("input-a-140x42", tm_a, "a:0.0", 140, draft)

        # A second, taller terminal should reveal older rows above the live
        # conversation, not leave a five-row gap below the editor.
        termios.tcsetwinsize(master_a, (54, 97))  # tmux uses one row for status
        assert_fit("narrow-primary", tm_a, "a:0.0", 97, draft)

        def live_tail(tm, rows, text):
            lines = tm("capture-pane", "-p").splitlines()
            if len(lines) != rows or text not in lines[-1]:
                return None
            if tm("display-message", "-p", "#{cursor_y}").strip() != str(rows - 1):
                return None
            body = [line.rstrip() for line in lines[:-2]]
            return body if any("END_TOK_2" in line for line in body) else None

        def aligned(text):
            primary = live_tail(tm_a, 53, text)
            secondary = live_tail(tm_b, 58, text)
            return primary and secondary and secondary[-len(primary):] == primary

        with tmux_viewer(env, root, sock_b, "b", ax_bin, sid, run_id, 103, 59) as (_, tm_b):
            wait("taller late attach keeps newest OMP reply and prompt aligned", lambda: aligned(draft))
            tm_b("send-keys", "-l", "x")
            assert_fit("taller-input", tm_b, "b:0.0", 103, draft + "x")
            wait("taller prompt after handoff", lambda: live_tail(tm_b, 58, draft + "x"))
            tm_a("send-keys", "BSpace")
            assert_fit("smaller-input", tm_a, "a:0.0", 97, draft)
            wait("return to smaller pane retains the current reply in both", lambda: aligned(draft))

        assert len(server.requests) == 2, f"focus/passive resizes auto-typed: {server.requests}"
        assert_single_omp(env, root, ax_bin, sid, run_id, 1)
    print("[tmux] PASS (shrink, grow, rapid burst, streaming, stable focus, input handoff, draft+SGR)", flush=True)


def check_rex_resize(env, root: Path, ax_bin: Path, server, sid: str, run_id: str, req_count: int):
    rex = shutil.which("rex")
    if not rex:
        print("[rex] SKIP (rex not in PATH)", flush=True)
        return
    print("[rex] starting isolated rex server...", flush=True)
    d = root / "rex-run"
    d.mkdir(exist_ok=True)
    sock = d / "rex.sock"
    addr = "unix://" + str(sock)
    init = d / "init.lua"
    init.touch()
    renv = dict(env, REX_SERVER=addr, REX_CONFIG=str(init))

    def rcmd(*args, check=True):
        return run_cmd(renv, root / "project", rex, "--autostart=false", "--server", addr, *args, check=check)

    log = (d / "rex.log").open("w")
    srv = sp.Popen(
        [rex, "--autostart=false", "server", "run", "--listen", addr, "--state-dir", str(d), "--config", str(init), "--restore=false"],
        cwd=root / "project",
        env=renv,
        stdin=sp.DEVNULL,
        stdout=log,
        stderr=log,
    )
    try:
        wait("rex server ready", lambda: sock.is_socket() and rcmd("api", "call", "server.version", check=False), seconds=12)
        rcmd("new", "Zoom", "--json", "--cwd", str(root / "project"), "--shell=none", "--", str(ax_bin), "__ax_view", sid, run_id)
        bid = wait("rex block", lambda: rcmd("block", "ls", "-A", "-q", "--short=false").splitlines())[0]
        sess_id = json.loads(rcmd("session", "inspect", "--json"))["session_id"]

        def resize_rex(cols: int, rows: int):
            rcmd(
                "api",
                "call",
                "-s",
                "Zoom",
                "com.superlogical.terminal.resize",
                json.dumps({"session_id": sess_id, "block_id": bid, "args": {"columns": cols, "rows": rows}}),
            )

        def assert_rex_fit(label: str, want_cols: int):
            def settled():
                cap = rcmd("block", "capture", "-b", bid, "--trim")
                if "ZOOM_DRAFT_42" not in cap:
                    return None
                if status_line_width(cap) != want_cols:
                    return None
                return cap

            return wait(f"rex {label} ({want_cols} cols)", settled, seconds=10)

        resize_rex(160, 48)
        assert_rex_fit("init-160x48", 160)
        for cols, rows in [(110, 34), (72, 22), (160, 48)]:
            resize_rex(cols, rows)
            assert_rex_fit(f"step-{cols}x{rows}", cols)

        # Rapid burst in Rex must coalesce cleanly without scrollback blowup.
        for cols, rows in [(140, 42), (110, 34), (84, 26), (68, 22)]:
            resize_rex(cols, rows)
            time.sleep(0.025)
        cap = assert_rex_fit("rapid-burst-68x22", 68)
        lines = [ln for ln in cap.splitlines() if ln.strip()]
        assert len(lines) <= 45, f"rex rapid burst caused scrollback storm: {len(lines)} lines"
        assert len(server.requests) == req_count, f"rex resizes auto-typed: {server.requests}"
        assert_single_omp(env, root, ax_bin, sid, run_id, 1)
    finally:
        srv.terminate()
        try:
            srv.wait(timeout=4)
        except sp.TimeoutExpired:
            srv.kill()
        log.close()
    print("[rex] PASS (shrink, grow, rapid burst coalescing, draft intact, single PTY)", flush=True)


def check_tern_zoom(env, root: Path, ax_bin: Path, server, sid: str, run_id: str, req_count: int, shot_dir: Path | None, native: bool):
    tern = shutil.which("tern")
    if not tern:
        print("[tern] SKIP (tern not in PATH)", flush=True)
        return
    print("[tern] starting isolated tern serve...", flush=True)
    mode = "chat" if native else "terminal"
    d = root / f"tern-{mode}"
    if shot_dir:
        shot_dir = shot_dir / mode
    env = dict(env, AX_TERN_NATIVE_CHAT="1" if native else "0")
    d.mkdir(exist_ok=True)
    sock = d / "control.sock"
    cfg = d / "settings"
    cfg.mkdir(exist_ok=True)
    (d / "tern").mkdir(exist_ok=True)
    out_dir = shot_dir if shot_dir else (d / "out")
    out_dir.mkdir(parents=True, exist_ok=True)

    tenv = dict(
        env,
        TERN_CONFIG_DIR=str(cfg),
        TERN_DAEMON_SOCKET=str(d / "daemon.sock"),
        STENCIL_FIXTURE_ROOT=str(d / "tern"),
    )

    def ctl(*args):
        return run_cmd(tenv, d, tern, "ctl", "--control", str(sock), *args, timeout=10).strip()

    launcher = d / "attach"
    exports = "\n".join(f"export {k}={shlex.quote(v)}" for k, v in env.items())
    launcher.write_text(f"#!/bin/sh\n{exports}\nexec {shlex.quote(str(ax_bin))} __ax_view {shlex.quote(sid)} {shlex.quote(run_id)}\n")
    launcher.chmod(0o700)

    log = (d / "tern.log").open("w")
    proc = sp.Popen(
        [tern, "serve", "--control", str(sock), "--out", str(out_dir), "-e", "/bin/sh"],
        cwd=root / "project",
        env=tenv,
        stdout=log,
        stderr=log,
        start_new_session=True,
    )
    try:
        wait("tern serve socket", lambda: proc.poll() is not None or sock.is_socket(), seconds=10)
        assert proc.poll() is None, f"tern serve exited early: {(d / 'tern.log').read_text()[-400:]}"
        time.sleep(0.5)
        ctl("size", "1280", "800")
        time.sleep(0.3)

        for ch in str(launcher):
            ctl("key", ch)
        ctl("key", "Enter")
        time.sleep(1.5)

        def pane_size():
            st = json.loads(ctl("state"))
            p = st["panes"][0] if st.get("panes") else st.get("focused", {})
            return int(p.get("cols", 0)), int(p.get("rows", 0))

        base_cols, base_rows = pane_size()
        assert base_cols > 80 and base_rows > 25, f"unexpected tern base size: {(base_cols, base_rows)}"
        if shot_dir:
            ctl("shot", "01-tern-base")

        # Simulate Cmd++ zoom in (5 steps).
        for _ in range(5):
            ctl("key", "Meta+=")
            time.sleep(0.06)
        zoomed_cols, zoomed_rows = wait(
            "tern zoom in",
            lambda: pane_size() if pane_size()[0] < base_cols - 20 else None,
            seconds=6,
        )
        time.sleep(0.4)
        if shot_dir:
            ctl("shot", "02-tern-zoomed-in")

        # Simulate Cmd+- zoom back out (5 steps).
        for _ in range(5):
            ctl("key", "Meta+-")
            time.sleep(0.06)
        restored_cols, restored_rows = wait(
            "tern zoom out",
            lambda: pane_size() if pane_size()[0] == base_cols and pane_size()[1] == base_rows else None,
            seconds=6,
        )
        time.sleep(0.4)
        if shot_dir:
            ctl("shot", "03-tern-restored")

        # Rapid Cmd++ burst (6 steps without pause).
        for _ in range(6):
            ctl("key", "Meta+=")
            time.sleep(0.015)
        burst_cols, burst_rows = wait(
            "tern rapid burst",
            lambda: pane_size() if pane_size()[0] < zoomed_cols else None,
            seconds=6,
        )
        time.sleep(0.4)
        if shot_dir:
            ctl("shot", "04-tern-burst")

        assert len(server.requests) == req_count, f"tern zoom auto-typed: {server.requests}"
        assert_single_omp(env, root, ax_bin, sid, run_id, 1)
        print(
            f"[tern {mode}] PASS (base={base_cols}x{base_rows} -> in={zoomed_cols}x{zoomed_rows} "
            f"-> out={restored_cols}x{restored_rows} -> burst={burst_cols}x{burst_rows}, single PTY)",
            flush=True,
        )
    finally:
        if proc.poll() is None:
            with contextlib.suppress(Exception):
                ctl("quit")
                proc.wait(timeout=3)
            if proc.poll() is None:
                proc.terminate()
                proc.wait(timeout=4)
        log.close()


def main():
    parser = argparse.ArgumentParser(description="Private offline OMP zoom/resize regression smoke")
    parser.add_argument("--ax", default="./ax", help="Path to ax binary (default: ./ax)")
    parser.add_argument("--skip-rex", action="store_true", help="Skip isolated Rex resize check")
    parser.add_argument("--skip-tern", action="store_true", help="Skip isolated Tern zoom check")
    parser.add_argument("--shot", type=Path, default=None, help="Optional directory to save Tern screenshots")
    args = parser.parse_args()

    ax_bin = Path(args.ax).resolve()
    if not ax_bin.is_file():
        raise SystemExit(f"ax binary not found: {ax_bin}")

    signal.signal(signal.SIGTERM, lambda s, _: (_ for _ in ()).throw(KeyboardInterrupt(f"signal {s}")))
    with tempfile.TemporaryDirectory(dir="/tmp", prefix="ax-omp-zoom-") as tmp, \
            http.server.ThreadingHTTPServer(("127.0.0.1", 0), LoopbackHandler) as server:
        server.requests = []
        threading.Thread(target=server.serve_forever, daemon=True).start()
        root = Path(tmp).resolve()
        env = setup_sandbox(root, ax_bin, server.server_port)
        try:
            with managed_omp_session(env, root, ax_bin) as (sid, run_id):
                check_tmux_matrix(env, root, ax_bin, server, sid, run_id)
                if not args.skip_rex:
                    check_rex_resize(env, root, ax_bin, server, sid, run_id, len(server.requests))
                if not args.skip_tern:
                    for native in (False, True):
                        check_tern_zoom(env, root, ax_bin, server, sid, run_id, len(server.requests), args.shot, native)
        finally:
            server.shutdown()
        print("ALL OMP ZOOM SMOKE CHECKS PASSED", flush=True)


if __name__ == "__main__":
    main()
