#!/usr/bin/env python3
"""python3 scripts/concurrent-viewers.py --ax ./ax

Local integration check: Python 3.11+, Pi with Node, Tern and Rex 1.0.1,
stock tmux. No app windows, existing mux servers or provider accounts needed.
Pass --large-tmux to test a larger primary; a reply outside the smaller
viewports is a failure, even when it was saved to the correct conversation.
"""

import argparse
import contextlib
import http.server
import json
import os
from pathlib import Path
import pty
import shlex
import shutil
import subprocess as sp
import sys
import tempfile
import termios
import threading
import time


def wait(label, probe, seconds=10):
    deadline = time.monotonic() + seconds
    while time.monotonic() < deadline:
        if result := probe():
            return result
        time.sleep(0.08)
    raise AssertionError(f"timeout: {label}")


class Loopback(http.server.BaseHTTPRequestHandler):
    def log_message(self, *args):
        pass

    def do_POST(self):
        body = json.loads(self.rfile.read(int(self.headers["Content-Length"])))
        content = body["messages"][-1]["content"]
        if isinstance(content, list):
            content = "".join(x["text"] for x in content if x["type"] == "text")
        self.server.requests.append(content)
        self.send_response(200)
        self.send_header("Content-Type", "text/event-stream")
        self.end_headers()
        for delta in ({"role": "assistant", "content": "receipt-" + content}, {}):
            chunk = {"id": "local", "model": "test-stream", "object": "chat.completion.chunk",
                     "created": int(time.time()), "choices": [{"index": 0, "delta": delta,
                     "finish_reason": None if delta else "stop"}]}
            self.wfile.write(b"data: " + json.dumps(chunk).encode() + b"\n\n")
        self.wfile.write(b"data: [DONE]\n\n")


def sandbox(root, ax, port):
    (root / "project").mkdir()
    bin_dir = root / "bin"
    bin_dir.mkdir()
    (bin_dir / "ax").symlink_to(ax)
    for name in ("tern", "tmux", "rex", "node", "pi"):
        exe = shutil.which(name)
        if not exe:
            raise SystemExit(f"missing prerequisite: {name}")
        if name == "pi":
            # Record every invocation, including a second writer for the same ID.
            launcher = bin_dir / name
            launcher.write_text(f'#!/bin/sh\necho $$ >> "$HOME/launches"\nexec {shlex.quote(exe)} "$@"\n')
            launcher.chmod(0o700)
        else:
            (bin_dir / name).symlink_to(exe)
    store = root / ".pi/agent"
    store.mkdir(parents=True)
    provider = {"baseUrl": f"http://127.0.0.1:{port}/v1", "api": "openai-completions",
                "apiKey": "loopback", "models": [{"id": "test-stream", "contextWindow": 128000,
                                                 "maxTokens": 2048}]}
    (store / "models.json").write_text(json.dumps({"providers": {"plane": provider}}))
    (store / "settings.json").write_text(json.dumps({
        "defaultProvider": "plane", "defaultModel": "test-stream", "defaultThinkingLevel": "off",
        "lastChangelogVersion": "1.9.1", "radiusIntroShown": True,
    }))
    env = dict(HOME=str(root), USER=os.environ.get("USER", "test"), SHELL="/bin/sh",
               PATH=f"{bin_dir}:/usr/bin:/bin:/usr/sbin:/sbin", LANG="en_US.UTF-8", TERM="xterm-256color",
               TMPDIR=str(root), TMUX_TMPDIR=str(root), PI_OFFLINE="1", PI_SKIP_VERSION_CHECK="1",
               NO_UPDATE_NOTIFIER="1", AX_CONFIG=str(root / "none.toml"))
    for key in ("CONFIG_HOME", "CACHE_HOME", "STATE_HOME", "DATA_HOME", "RUNTIME_DIR"):
        (root / key).mkdir(mode=0o700)
        env["XDG_" + key] = str(root / key)
    for mux in ("none", "tern", "rex", "tmux"):
        (root / f"{mux}.toml").write_text(
            f'offline=true\nauto_update=false\nauto_stores=true\ndefault_location="all"\nmux="{mux}"\n')
    return env


def command(env, *args, check=True):
    r = sp.run(args, cwd=Path(env["HOME"]) / "project", env=env, stdin=sp.DEVNULL,
               capture_output=True, text=True, timeout=12)
    if check and r.returncode:
        raise AssertionError((args, r.returncode, r.stdout[-500:], r.stderr[-500:]))
    return r.stdout if not r.returncode else None


@contextlib.contextmanager
def terminal(env, *args, size=(44, 160)):
    master, slave = pty.openpty()
    termios.tcsetwinsize(slave, size)
    # A tty on stdin alone is not a controlling terminal. Establish ownership
    # in a fresh process (the provider thread rules out preexec_fn).
    login = "import os,sys; os.login_tty(0); os.execvp(sys.argv[1], sys.argv[1:])"
    proc = sp.Popen([sys.executable, "-c", login, *args], stdin=slave, stdout=slave,
                    stderr=slave, env=env, cwd=Path(env["HOME"]) / "project")
    os.close(slave)
    output = bytearray()

    def drain():
        with contextlib.suppress(OSError):
            while data := os.read(master, 16384):
                output.extend(data)

    reader = threading.Thread(target=drain, daemon=True)
    reader.start()
    try:
        yield proc, output, master
    finally:
        if proc.poll() is None:
            proc.terminate()
        proc.wait(timeout=5)
        reader.join(timeout=1)
        os.close(master)


@contextlib.contextmanager
def client(base, name, tmux_size, native_chat=False):
    root = Path(base["HOME"])
    project = root / "project"
    d = Path(tempfile.mkdtemp(prefix=name, dir=root))
    sock = str(root / f"{name}.sock")
    env = dict(base, AX_CONFIG=str(root / f"{name}.toml"), TMPDIR=str(d))
    if name == "tern":
        if native_chat:
            env.pop("AX_TERN_NATIVE_CHAT", None)
        else:
            env["AX_TERN_NATIVE_CHAT"] = "0"
    # Use the mux's own tty for both visits, including actual input and resize.
    # A mux login shell may have reset HOME and PATH. Pin both visits to the
    # fixture binary and stores without losing the mux-provided pane identity.
    pick = shlex.join([str(root / "bin" / "ax"), "pick"])
    driver = ["/usr/bin/env", *(f"{k}={v}" for k, v in env.items()), "/bin/sh", "-c",
              f"{pick} && {pick} && printf 'REPEAT_DONE\\n' && exec /bin/cat"]
    cmd = lambda *args, **kw: command(env, *prefix, *args, **kw)
    with contextlib.ExitStack() as stack:
        if name == "tmux":
            prefix = ["tmux", "-S", sock, "-f", "/dev/null"]
            proc, output, _ = stack.enter_context(terminal(env, *prefix, "new-session", "-s", "Sandbox",
                                                          shlex.join(driver), size=tmux_size))
            stack.callback(cmd, "kill-server", check=False)
            wait("tmux client", lambda: Path(sock).is_socket() or proc.poll() is not None)
            assert proc.poll() is None, output[-500:]
            def panes():
                return cmd("list-panes", "-a", "-F", "#{pane_id}").splitlines()
            key = lambda pane, detach: cmd("send-keys", "-t", pane, "C-]" if detach else "Enter")
            def focus(pane):
                cmd("select-window", "-t", pane)
                cmd("select-pane", "-t", pane)
            focused = lambda: cmd("display-message", "-p", "#{pane_id}").strip()
            viewer_pid = lambda pane: int(cmd("display-message", "-p", "-t", pane, "#{pane_pid}").strip())
            capture = lambda pane: cmd("capture-pane", "-pt", pane)
        else:
            if name == "tern":
                env.update(TERN_DAEMON_SOCKET=sock, TERN_PANE_SOCKET=sock, TERN_WINDOW_KEY="",
                           TERN_CONFIG_DIR=str(d), TERM_PROGRAM="tern", TERN_EXE=shutil.which("tern"))
                prefix = ["tern"]
                server = ["tern", "daemon", "--socket", sock]
                probe = ["ls", "--window", "", "--json"]
                def panes():
                    return [str(b["id"]) for s in json.loads(cmd(*probe))["sessions"]
                            for t in s["tabs"] for b in t["blocks"]]
                key = lambda pane, detach: cmd("send", "--window", "", pane, "keys", "Ctrl+]" if detach else "Enter")
                focus = lambda pane: cmd("focus", "--window", "", pane)
                def focused():
                    return next(str(b["id"]) for s in json.loads(cmd(*probe))["sessions"] if s["shown"]
                                for t in s["tabs"] if t["shown"] for b in t["blocks"] if b["focused"])
                viewer_pid = lambda pane: int(json.loads(cmd("process", "--window", "", pane, "--json"))["foreground"]["pid"])
                capture = lambda pane: cmd("capture", "--window", "", "--surfaces", pane)
                launch = ["new", "--window", "", "session", "Sandbox", "--cwd", str(project)]
            else:
                addr = "unix://" + sock
                init = d / "init.lua"
                init.touch()
                env.update(REX_SERVER=addr, REX_CONFIG=str(init))
                prefix = ["rex", "--autostart=false", "--server", addr]
                server = ["rex", "--autostart=false", "server", "run", "--listen", addr,
                          "--state-dir", str(d), "--config", str(init), "--restore=false"]
                probe = ["api", "call", "server.version"]
                def panes():
                    return cmd("block", "ls", "-A", "-q", "--short=false").splitlines()
                key = lambda pane, detach: cmd("send-key", "-b", pane, "ctrl+]" if detach else "enter")
                focus = lambda pane: cmd("api", "call", "-s", "Sandbox", "session.focus_block",
                                         json.dumps({"block_id": pane}))
                def focused():
                    session = json.loads(cmd("session", "inspect", "--json"))
                    return next(w["focused_block_id"] for w in session["windows"]
                                if w["window_id"] == session["active_window_id"])
                viewer_pid = lambda pane: int(json.loads(cmd(
                    "api", "call", "-s", "Sandbox", "com.superlogical.terminal.process",
                    json.dumps({"block_id": pane})))["foreground"]["pid"])
                capture = lambda pane: cmd("block", "capture", "-b", pane, "--trim")
                launch = ["new", "Sandbox", "--json", "--cwd", str(project), "--shell=none"]
            log = stack.enter_context((d / "server.log").open("w"))
            server_proc = sp.Popen(server, cwd=project, env=env, stdin=sp.DEVNULL, stdout=log, stderr=log)
            stack.callback(server_proc.wait, timeout=6)
            if name == "tern":
                stack.callback(cmd, "daemon", "stop", "--socket", sock, check=False)
            else:
                stack.callback(server_proc.terminate)
            wait(name + " private socket", lambda: Path(sock).is_socket() and cmd(*probe, check=False))
            assert not panes()
            if name == "tern" and json.loads(cmd(*probe))["sessions"]:
                # The private daemon persists its last empty session across restart.
                launch = ["new", "--window", "", "tab", "Sandbox", "--cwd", str(project)]
            cmd(*launch, "--", *driver)
        origin, = wait(name + " origin", panes)
        dest = None
        dest_pid = None
        picker_brand = " ".join(command(base, "ax", "version").split()[:2])
        assert picker_brand.startswith("ax "), picker_brand

        def enter(repeat=False):
            nonlocal dest, dest_pid
            if repeat:
                assert dest and dest != origin and dest_pid, (name, origin, dest, dest_pid)
                focus(origin)
                wait(name + " origin focus", lambda: focused() == origin)
            else:
                assert panes() == [origin] and focused() == origin, (name, panes(), focused())
            try:
                def ready():
                    screen = capture(origin)
                    return picker_brand in screen and "pi" in screen and "project" in screen
                wait(name + " picker", ready)
                key(origin, False)
                if not repeat:
                    def opened():
                        cur = panes()
                        others = [p for p in cur if p != origin]
                        return others[0] if len(cur) == 2 and len(others) == 1 else None
                    dest = wait(name + " destination", opened)
                    wait(name + " focus", lambda: focused() == dest)
                else:
                    wait(name + " repeat focus", lambda: focused() == dest)
                    wait(name + " repeat exit", lambda: "REPEAT_DONE" in capture(origin))
                def attached():
                    screen = capture(dest)
                    if name == "tern" and native_chat:
                        return picker_brand not in screen and (
                            "AX native Tern chat" in screen or "receipt-" in screen or "composer" in screen.lower()
                        )
                    # A smaller client sees the editing prompt but may not
                    # see the model name on the right of the shared grid.
                    return picker_brand not in screen and "~/project" in screen
                wait(name + " attached", attached)
            except AssertionError:
                print(name, "origin:", capture(origin)[-1200:], flush=True)
                if dest:
                    print(name, "dest:", capture(dest)[-1200:], flush=True)
                print(name, "panes:", panes(), "focused:", focused(), flush=True)
                raise
            cur = panes()
            assert len(cur) == 2 and set(cur) == {origin, dest} and focused() == dest, (name, cur, origin, dest, focused())
            pid = viewer_pid(dest)
            assert pid > 1, (name, dest, pid)
            if repeat:
                assert pid == dest_pid, (name, dest, dest_pid, pid)
            else:
                dest_pid = pid
            return dest

        def detach():
            assert dest and dest != origin, (name, origin, dest)
            key(dest, True)

        yield enter, lambda: capture(dest), cmd, detach, lambda: viewer_pid(dest)


def exercise(env, requests, tmux_size):
    env = dict(env, AX_TERN_NATIVE_CHAT="0")
    def ax(*args, check=True):
        return command(env, "ax", *args, check=check)

    root = Path(env["HOME"])
    sid = json.loads(ax("new", "--detach", "--dir", str(root / "project"), "--json", "pi"))["id"]

    def inspect():
        return json.loads(ax("inspect", sid, "--json", check=False) or "{}")

    def ready():
        info = inspect()
        return info.get("managed") and info["capabilities"]["terminal"] and info["run_id"]

    def connected_clients(info):
        reg = info.get("client_registry") or {}
        return sorted(
            (c.get("kind", ""), c.get("id", ""))
            for c in reg.get("clients", [])
            if c.get("connected")
        )

    def check(count, launches=1):
        info = inspect()
        assert info["id"] == sid and info["managed"] and info["state"] == "live", info
        assert info["run_id"] == run and info["viewers"] == count, info
        rows = json.loads(ax("list", "--json"))["sessions"]
        assert [(r["id"], r.get("managed_run_id")) for r in rows] == [(sid, run)], rows
        pids = (root / "launches").read_text().splitlines()
        assert len(pids) == launches, pids
        os.kill(int(pids[-1]), 0)
        return info

    def visible(text, *names):
        for name in names or viewers:
            capture = viewers[name][1]
            try:
                wait(f"{name} screen: {text}", lambda: text in capture())
            except AssertionError:
                for mux, (_, snap, _, _, _) in viewers.items():
                    print(mux, [(i, row[:100]) for i, row in enumerate(snap().splitlines(), 1) if row.strip()])
                print("requests:", requests, flush=True)
                raise

    try:
        run = wait("managed Pi", ready)
        print("Pi", sid, "run", run, flush=True)
        with contextlib.ExitStack() as stack:
            viewers = {}
            targets = {}
            tern_server = stack.enter_context(contextlib.ExitStack())
            for name in ("tmux", "rex", "tern"):
                owner = tern_server if name == "tern" else stack
                viewers[name] = owner.enter_context(client(env, name, tmux_size))
                targets[name] = viewers[name][0]()
                check(len(viewers))
            before_clients = connected_clients(check(3))
            assert len(before_clients) == 3, before_clients
            for name, (enter, _, _, _, _) in viewers.items():
                reused = enter(repeat=True)
                assert reused == targets[name], (name, reused, targets[name])
                after = check(3)
                assert connected_clients(after) == before_clients, (name, before_clients, connected_clients(after))
                print("PASS", name, targets[name], "repeat Enter reused destination, three viewers", flush=True)

            tmux, rex, tern = [v[2] for v in viewers.values()]
            first = "draft" + sid[:6]
            prompt = first + "rextern"
            tmux("send-keys", "-t", targets["tmux"], "-l", first)
            visible(first)
            rex("send", "-b", targets["rex"], "rex")
            visible(first + "rex")
            assert not requests, requests
            # Stock Tern run types the final word and Return into this private block.
            tern("run", "--window", "", targets["tern"], "tern")
            visible("receipt-" + prompt)
            assert requests == [prompt], requests
            check(3)
            print("PASS shared draft and one reply:", prompt, flush=True)

            # Remove the native layout so Tern restarts with an empty window.
            tern("kill", "--window", "", "session", "Sandbox")
            tern_server.close()
            del viewers["tern"]
            wait("two survivors", lambda: inspect().get("viewers") == 2)
            check(2)
            rex("send", "-b", targets["rex"], "alive")
            visible("alive", "tmux")
            tmux("send-keys", "-t", targets["tmux"], "-l", "again")
            visible("aliveagain", "rex")
            viewers["tern"] = stack.enter_context(client(env, "tern", tmux_size))
            targets["tern"] = viewers["tern"][0]()
            check(3)
            visible("aliveagain")
            print("PASS interactive survivors and Tern restart", flush=True)

            # Interactive Ctrl-] detach drops each native viewer cleanly without harming survivors.
            for idx, name in enumerate(("tmux", "rex", "tern"), 1):
                viewers[name][3]()
                want = 3 - idx
                wait(f"{name} detach -> {want}", lambda want=want: inspect().get("viewers") == want)
                check(want)
                if want:
                    remaining = [m for m in ("tmux", "rex", "tern")[idx:]]
                    visible("aliveagain", *remaining)
            print("PASS interactive Ctrl-] detach across tmux, rex, tern", flush=True)

        wait("all viewers gone", lambda: inspect().get("viewers") == 0)
        check(0)
        ax("kill", sid)
        wait("stopped history", lambda: (i := inspect()).get("id") == sid and not i["managed"] and i["state"] != "live")
        previous = run
        with terminal(env, "ax", "attach", sid) as (proc, screen, fd):
            run = wait("cold resume", ready)
            assert run != previous
            wait("saved reply after resume", lambda: ("receipt-" + prompt).encode() in screen or proc.poll() is not None)
            assert proc.poll() is None, screen[-500:]
            with terminal(env, "ax", "__ax_view", sid, previous) as (stale, error, _):
                assert stale.wait(timeout=5) != 0
            # An expired run may already have lost its private socket. A generic
            # failure (e.g. missing controlling terminal) is not a rejection.
            assert b"run is unavailable" in error or b"generation changed" in error, error
            check(1, launches=2)
            os.write(fd, b"\x1d")
            wait("cold viewer detach", lambda: inspect().get("viewers") == 0)
        assert requests == [prompt], requests
        print("PASS cold resume", sid, "run", run, "obsolete run rejected")
    finally:
        ax("kill", sid, check=sys.exc_info()[0] is None)


def exercise_tern_native_chat(env, requests, tmux_size):
    env = dict(env)
    env.pop("AX_TERN_NATIVE_CHAT", None)

    def ax(*args, check=True):
        return command(env, "ax", *args, check=check)

    root = Path(env["HOME"])
    sid = json.loads(ax("new", "--detach", "--dir", str(root / "project"), "--json", "pi"))["id"]

    def inspect():
        return json.loads(ax("inspect", sid, "--json", check=False) or "{}")

    def ready():
        info = inspect()
        return info.get("managed") and info["capabilities"]["terminal"] and info["run_id"]

    def connected_clients(info):
        reg = info.get("client_registry") or {}
        return sorted(
            (c.get("kind", ""), c.get("id", ""))
            for c in reg.get("clients", [])
            if c.get("connected")
        )

    def check(count, launches=1):
        info = inspect()
        assert info["id"] == sid and info["managed"] and info["state"] == "live", info
        assert info["run_id"] == run and info["viewers"] == count, info
        rows = json.loads(ax("list", "--json"))["sessions"]
        assert [(r["id"], r.get("managed_run_id")) for r in rows] == [(sid, run)], rows
        pids = (root / "launches").read_text().splitlines()
        assert len(pids) == launches, pids
        os.kill(int(pids[-1]), 0)
        return info

    try:
        run = wait("managed Pi (native chat)", ready)
        print("Pi native chat", sid, "run", run, flush=True)
        with contextlib.ExitStack() as stack:
            tmux_enter, tmux_cap, tmux, tmux_detach, _ = stack.enter_context(client(env, "tmux", tmux_size))
            tmux_pane = tmux_enter()
            check(1)

            tern_enter, tern_cap, tern, tern_detach, tern_pid = stack.enter_context(
                client(env, "tern", tmux_size, native_chat=True)
            )
            tern_pane = tern_enter()
            initial_pid = tern_pid()
            info = check(2)
            before_clients = connected_clients(info)
            assert len(before_clients) == 2 and all(k == "tty" for k, _ in before_clients), before_clients
            print("PASS tern native chat focus & registration", tern_pane, "pid", initial_pid, flush=True)

            # Repeat Enter in Tern picker must reuse the same native chat tab & PID.
            reused = tern_enter(repeat=True)
            assert reused == tern_pane and tern_pid() == initial_pid, (reused, tern_pane, tern_pid(), initial_pid)
            after_repeat = check(2)
            assert connected_clients(after_repeat) == before_clients, (before_clients, connected_clients(after_repeat))
            print("PASS tern native chat repeat Enter reused same PID", initial_pid, flush=True)

            # Distinct local drafts on the same Session: Tern composer draft must
            # never leak into the shared PTY or launch a duplicate harness, and an
            # unsubmitted PTY draft in tmux must refuse Tern guarded send fail-closed
            # while preserving Tern's local draft.
            tmux_draft = "pty" + sid[:6]
            tern_draft = "native" + sid[:6]
            tmux("send-keys", "-t", tmux_pane, "-l", tmux_draft)
            wait("tmux draft visible", lambda: tmux_draft in tmux_cap())
            tern("send", "--window", "", tern_pane, "text", tern_draft)
            time.sleep(0.25)
            tmux_screen = tmux_cap()
            assert tmux_draft in tmux_screen and tern_draft not in tmux_screen, tmux_screen[-800:]
            assert "_tsp;" not in tmux_screen, tmux_screen[-800:]
            assert not requests, requests
            check(2)

            # Attempting guarded send in Tern while tmux holds an unsubmitted PTY draft
            # must refuse without sending or leaking bytes into tmux.
            tern("send", "--window", "", tern_pane, "keys", "Enter")
            time.sleep(0.4)
            assert not requests, requests
            tmux_screen = tmux_cap()
            assert tern_draft not in tmux_screen, tmux_screen[-800:]
            check(2)
            print("PASS distinct local draft & guarded refusal while PTY has draft", flush=True)

            # Submit tmux's draft -> both tmux and Tern native chat observe the reply
            # on the same Session with 1 harness launch.
            tmux("send-keys", "-t", tmux_pane, "Enter")
            wait("tmux reply", lambda: ("receipt-" + tmux_draft) in tmux_cap(), seconds=15)
            try:
                wait("tern native chat observes tmux reply", lambda: ("receipt-" + tmux_draft) in tern_cap(), seconds=15)
            except AssertionError:
                print("tern surface:", tern_cap()[-1500:], flush=True)
                print("tmux screen:", tmux_cap()[-1000:], flush=True)
                raise
            assert requests == [tmux_draft], requests
            check(2)

            # Now that the shared PTY is idle and clean, Enter in Tern submits its
            # preserved local draft through guarded send.
            tern("send", "--window", "", tern_pane, "keys", "Enter")
            try:
                wait("tern guarded send request", lambda: len(requests) == 2, seconds=15)
                wait("tern native chat renders guarded reply", lambda: ("receipt-" + tern_draft) in tern_cap(), seconds=15)
                wait("tmux sees same Session reply", lambda: ("receipt-" + tern_draft) in tmux_cap(), seconds=15)
            except AssertionError:
                print("requests:", requests, flush=True)
                print("tern surface:", tern_cap()[-1500:], flush=True)
                print("tmux screen:", tmux_cap()[-1000:], flush=True)
                raise
            assert requests == [tmux_draft, tern_draft], requests
            after_send = check(2)
            reg_send = after_send.get("client_registry") or {}
            assert (reg_send.get("last_interaction") or {}).get("kind") == "tty", reg_send
            assert (reg_send.get("last_interaction") or {}).get("type") == "send", reg_send
            assert connected_clients(after_send) == before_clients, (before_clients, connected_clients(after_send))
            print("PASS tern native chat guarded send on shared Session:", tern_draft, flush=True)

            # Ctrl+T escapes to the real PTY terminal inline (same PID, deduplicated
            # viewer count), and Ctrl+] returns cleanly to native Tern chat.
            tern("send", "--window", "", tern_pane, "keys", "Ctrl+t")
            try:
                wait("tern Ctrl+T real terminal", lambda: "~/project" in tern_cap() and ("receipt-" + tern_draft) in tern_cap(), seconds=12)
            except AssertionError:
                print("tern after Ctrl+T:", tern_cap()[-1500:], flush=True)
                raise
            assert tern_pid() == initial_pid, (tern_pid(), initial_pid)
            check(2)

            tern("send", "--window", "", tern_pane, "keys", "Ctrl+]")
            try:
                wait("tern return to native chat", lambda: "~/project" not in tern_cap() and ("receipt-" + tern_draft) in tern_cap(), seconds=12)
            except AssertionError:
                print("tern after return Ctrl+]:", tern_cap()[-1500:], flush=True)
                raise
            assert tern_pid() == initial_pid, (tern_pid(), initial_pid)
            check(2)
            print("PASS tern Ctrl+T escape to real terminal and return to native chat", flush=True)

            # Ctrl+] in native Tern chat detaches cleanly, unregistering the Tern
            # client without harming the harness or surviving tmux viewer.
            tern_detach()
            try:
                wait("tern native detach -> 1 viewer", lambda: inspect().get("viewers") == 1, seconds=12)
            except AssertionError:
                print("inspect after tern_detach:", inspect(), flush=True)
                print("tern process:", tern("process", "--window", "", tern_pane, "--json", check=False), flush=True)
                print("tern cap after detach:", tern_cap()[-1200:], flush=True)
                raise
            after_detach = check(1)
            assert len(connected_clients(after_detach)) == 1, connected_clients(after_detach)
            tmux("send-keys", "-t", tmux_pane, "-l", "survivor")
            wait("tmux survivor unaffected", lambda: "survivor" in tmux_cap())
            tmux_detach()
            wait("tmux detach -> 0 viewers", lambda: inspect().get("viewers") == 0, seconds=12)
            check(0)
            print("PASS tern native chat Ctrl+] detach and cleanup", flush=True)
    finally:
        ax("kill", sid, check=sys.exc_info()[0] is None)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--ax", type=Path, default=Path("./ax"))
    parser.add_argument("--large-tmux", action="store_true", help="use a 160x44 primary, cropping smaller viewers")
    parser.add_argument("--scenario", choices=("all", "terminal", "native"), default="all",
                        help="which scenario(s) to run (default: all)")
    args = parser.parse_args()
    ax = args.ax.resolve(strict=True)
    if not __debug__:
        raise SystemExit("run without Python -O")
    tmux_size = (44, 160) if args.large_tmux else (25, 80)
    scenarios = (
        [("terminal", exercise), ("native", exercise_tern_native_chat)]
        if args.scenario == "all"
        else [("terminal", exercise)] if args.scenario == "terminal"
        else [("native", exercise_tern_native_chat)]
    )
    for label, fn in scenarios:
        print(f"=== scenario: {label} ===", flush=True)
        with tempfile.TemporaryDirectory(dir="/tmp", prefix=f"ax-{label}-") as home, \
                http.server.ThreadingHTTPServer(("127.0.0.1", 0), Loopback) as server:
            server.requests = []
            threading.Thread(target=server.serve_forever, daemon=True).start()
            try:
                # tmux reserves one row for its status line. Match the other terminals' 80x24 grid.
                fn(sandbox(Path(home).resolve(), ax, server.server_port), server.requests, tmux_size)
            finally:
                server.shutdown()


if __name__ == "__main__":
    main()
