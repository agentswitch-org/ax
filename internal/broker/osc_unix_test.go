//go:build darwin || linux

package broker

import (
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/axdir"
	"github.com/agentswitch-org/ax/internal/live"
	"github.com/agentswitch-org/ax/internal/shell"
	"github.com/charmbracelet/x/ansi/parser"
	"github.com/creack/pty"
)

const testToken = "dummy-token-replace-me"

func TestProgramResumePublishedVector(t *testing.T) {
	// https://superlogical.com/rex/docs/build/program-resume#valid-reports
	p := viewerProgram{token: testToken}
	if got := p.resume(74877, 1795543200, true); got != "\x1b]7577;pid=74877:time=1795543200:clear=1:mac=c30603369f98fef581a4098be889175b0c74f0641e49f8b25f4326cb38f97c93\x1b\\" {
		t.Fatal("incompatible OSC 7577 clear report")
	}
}

// A native test PTY must not inherit the invoking terminal's Client identity.
// A private tmux server will supply its own TMUX and TMUX_PANE to its viewer.
func fixtureTerminalEnv(extra ...string) []string {
	return shell.MergeEnv(os.Environ(), extra, "TMUX", "TMUX_PANE", "STY", "ZELLIJ", "ZELLIJ_SESSION_NAME", "ZELLIJ_PANE_ID",
		"HERDR_SOCKET_PATH", "HC_TERMINAL_ID", "TERN_PANE", "REX_BLOCK", "SSH_TTY", "OSC7577_TOKEN")
}

func launchViewer(t *testing.T, i Info, env ...string) (*exec.Cmd, *os.File) {
	t.Helper()
	return launchViewerArgs(t, []string{"__ax_view", i.ID, i.RunID}, env...)
}

func launchViewerArgs(t *testing.T, args []string, env ...string) (*exec.Cmd, *os.File) {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), os.Args[0], args...)
	cmd.Env = fixtureTerminalEnv(append([]string{"TERM=xterm-256color", "TERM_PROGRAM=rex", "OSC7577_TOKEN=" + testToken}, env...)...)
	master, err := pty.StartWithSize(cmd, &pty.Winsize{Cols: 80, Rows: 24})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		master.Close()
		if cmd.ProcessState == nil {
			cmd.Process.Kill()
			cmd.Wait()
		}
	})
	return cmd, master
}

func drainViewer(t *testing.T, cmd *exec.Cmd, master *os.File, success bool) string {
	t.Helper()
	timer := time.AfterFunc(3*time.Second, func() { cmd.Process.Kill(); master.Close() })
	defer timer.Stop()
	data, _ := io.ReadAll(master)
	if err := cmd.Wait(); (err == nil) != success {
		t.Fatalf("viewer exit: %v; output %q", err, data)
	}
	return string(data)
}

func checkResume(t *testing.T, output string, pid int, i Info, clear bool) {
	t.Helper()
	_, rest, _ := strings.Cut(output, "\x1b]7577;")
	report, _, ended := strings.Cut(rest, "\x1b\\")
	body, mac, ok := strings.Cut(report, ":mac=")
	if !ended || !ok || mac != fmt.Sprintf("%x", sha256.Sum256([]byte(body+":"+testToken))) || strings.Contains(output, testToken) {
		t.Fatalf("invalid viewer report: %q", output)
	}
	prefix := fmt.Sprintf("pid=%d:time=", pid)
	stamp, payload, _ := strings.Cut(strings.TrimPrefix(body, prefix), ":")
	when, err := strconv.ParseInt(stamp, 10, 64)
	if err != nil || !strings.HasPrefix(body, prefix) || time.Since(time.Unix(when, 0)).Abs() > 10*time.Second {
		t.Fatalf("wrong owner or timestamp: %q", body)
	}
	if clear {
		if payload != "clear=1" {
			t.Fatalf("expected clear: %q", payload)
		}
		return
	}
	args := strings.Split(strings.TrimPrefix(payload, "argv="), ",")
	if len(args) != 4 || !strings.HasPrefix(payload, "argv=") {
		t.Fatalf("unexpected payload %q", payload)
	}
	for idx, want := range []string{"ax", "__ax_view", i.ID, i.RunID} {
		got, err := base64.StdEncoding.DecodeString(args[idx])
		if err != nil || string(got) != want {
			t.Fatalf("unexpected viewer argument %d: %q", idx, got)
		}
	}
}

func readRegistration(t *testing.T, master *os.File) string {
	t.Helper()
	out := until(t, master, ":mac=")
	if _, rest, _ := strings.Cut(out, ":mac="); !strings.Contains(rest, "\x1b\\") {
		out += until(t, master, "\x1b\\")
	}
	return out
}

func TestProgramViewerLifecycle(t *testing.T) {
	t.Setenv("OSC7577_TOKEN", testToken)
	spec := isolate(t)
	spec.Argv[2] = `test -z "${OSC7577_TOKEN+set}" || exit 1; ` + spec.Argv[2]
	hook := axdir.StatePath("hookstate", spec.ID)
	identityFile(t, hook, "failed") // previous generation
	old := time.Now().Add(-time.Minute)
	if err := os.Chtimes(hook, old, old); err != nil {
		t.Fatal(err)
	}
	i := start(t, spec)
	cmd, master := launchViewer(t, i)
	out := readRegistration(t, master)
	checkResume(t, out, cmd.Process.Pid, i, false)
	if strings.Contains(out, "7501;") {
		t.Fatalf("startup without observed signal fabricated status: %q", out)
	}
	for _, tc := range []struct{ signal, state string }{{"working", "working"}, {"input", "blocked"}, {"stop", "idle"}} {
		if err := axdir.WriteFileAtomic(hook, []byte(tc.signal), 0600); err != nil {
			t.Fatal(err)
		}
		out := until(t, master, "\x1b]7501;state="+tc.state+":app=ax:id=ax\x1b\\")
		if strings.Contains(out, "7577;") || strings.Contains(out, "msg=") || strings.Contains(out, "title=") {
			t.Fatalf("unexpected state report: %q", out)
		}
	}
	if err := cmd.Process.Signal(syscall.SIGCONT); err != nil {
		t.Fatal(err)
	}
	checkResume(t, readRegistration(t, master), cmd.Process.Pid, i, false)
	_, _ = master.Write([]byte{0x1d})
	out = drainViewer(t, cmd, master, true)
	checkResume(t, out, cmd.Process.Pid, i, true)
	if !strings.Contains(out, "\x1b]7501;state=clear:id=ax\x1b\\") {
		t.Fatalf("detach left a status: %q", out)
	}
}

func TestProgramViewerLossKeepsResume(t *testing.T) {
	i := start(t, isolate(t))
	for _, signal := range []syscall.Signal{syscall.SIGHUP, syscall.SIGTERM} {
		cmd, master := launchViewer(t, i)
		checkResume(t, readRegistration(t, master), cmd.Process.Pid, i, false)
		if err := cmd.Process.Signal(signal); err != nil {
			t.Fatal(err)
		}
		if out := drainViewer(t, cmd, master, true); strings.Contains(out, "7577;") {
			t.Fatalf("terminal shutdown revoked resume: %q", out)
		}
	}
}

func TestProgramViewerStale(t *testing.T) {
	spec := isolate(t)
	spec.Harness = "omp"
	i := start(t, spec)
	if err := live.StartOMP(i.ID, i.PID); err != nil {
		t.Fatal(err)
	}
	path := routePath(i.PID)
	identityFile(t, path, i.ID+"\t"+i.ID)
	cmd, master := launchViewer(t, i)
	checkResume(t, readRegistration(t, master), cmd.Process.Pid, i, false)
	hook := axdir.StatePath("hookstate", i.ID)
	if err := os.MkdirAll(filepath.Dir(hook), 0700); err != nil {
		t.Fatal(err)
	}
	if err := axdir.WriteFileAtomic(hook, []byte("working"), 0600); err != nil {
		t.Fatal(err)
	}
	until(t, master, "\x1b]7501;state=working:app=omp:id=ax\x1b\\")
	identityFile(t, path, i.ID+"\t"+identityB)
	out := readRegistration(t, master)
	checkResume(t, out, cmd.Process.Pid, i, true)
	if !strings.Contains(out, "7501;state=clear") {
		t.Fatal("old Session status survived a native switch")
	}
	_, _ = master.Write([]byte{0x1d})
	drainViewer(t, cmd, master, true)
	for _, stale := range []Info{i, {ID: identityB, RunID: strings.Repeat("b", 32)}} {
		cmd, master := launchViewer(t, stale)
		out := drainViewer(t, cmd, master, false)
		if strings.Contains(out, "\x1b]75") {
			t.Fatalf("stale viewer advertised a restore: %q", out)
		}
		if stale.RunID != i.RunID && (!strings.Contains(out, "ax list --all --json") || strings.Contains(out, ".sock")) {
			t.Fatalf("missing run did not explain how to find the Session: %q", out)
		}
	}
}

func TestProgramEligibility(t *testing.T) {
	i := start(t, isolate(t))
	hook := axdir.StatePath("hookstate", i.ID)
	identityFile(t, hook, "working")
	after := i.Started.Add(time.Second)
	if err := os.Chtimes(hook, after, after); err != nil {
		t.Fatal(err)
	}
	for _, env := range [][]string{{"TMUX=outer"}, {"TERM=screen-256color"}, {"SSH_TTY=/dev/pts/0"}, {"ZELLIJ=1"}, {"TERM=dumb"}, {"TERM_PROGRAM=other", "OSC7577_TOKEN="}, {"OSC7577_TOKEN=short"}, {"OSC7577_TOKEN=" + testToken + ":"}, {"OSC7577_TOKEN=" + strings.Repeat("a", 65)}} {
		cmd, master := launchViewer(t, i, env...)
		wantStatus := len(env) == 1 && strings.HasPrefix(env[0], "OSC7577_TOKEN=")
		want := "ready"
		if wantStatus {
			want = "7501;state=working"
		}
		out := until(t, master, want)
		_, _ = master.Write([]byte{0x1d})
		out += drainViewer(t, cmd, master, true)
		if strings.Contains(out, "7577;") || strings.Contains(out, "7501;") != wantStatus {
			t.Fatalf("unexpected reports for %q: %q", env, out)
		}
	}
	p := viewerProgram{id: i.ID, run: i.RunID}
	if state, ok := p.probe(t.Context()); ok || state != "" {
		t.Fatalf("non-viewer got a status: (%q, %t)", state, ok)
	}
}

func TestProgramTernViewerAndReset(t *testing.T) {
	spec := isolate(t)
	spec.Argv[2] = `stty -echo; printf ready; read -r line; printf '\033c\033]7501;state=error:msg=secret\007\033]7577;argv=bad\033\\reset'; read -r line`
	i := start(t, spec)
	hook := axdir.StatePath("hookstate", i.ID)
	identityFile(t, hook, "working")
	after := i.Started.Add(time.Second)
	if err := os.Chtimes(hook, after, after); err != nil {
		t.Fatal(err)
	}
	cmd, master := launchViewer(t, i, "TERM_PROGRAM=tern", "OSC7577_TOKEN=")
	const working = "\x1b]7501;state=working:app=ax:id=ax\x1b\\"
	out := until(t, master, working)
	if !strings.Contains(out, "ready") {
		out += until(t, master, "ready")
	}
	_, _ = master.Write([]byte("reset\r"))
	out += until(t, master, working)
	_, _ = master.Write([]byte{0x1d})
	out += drainViewer(t, cmd, master, true)
	if strings.Count(out, working) != 2 || strings.Count(out, "7501;") != 3 || !strings.Contains(out, "reset") ||
		strings.Contains(out, "secret") || strings.Contains(out, "7577;") || strings.Contains(out, "argv=") {
		t.Fatalf("Tern status/restore stream: %q", out)
	}
	nested, inner := launchViewer(t, i, "TERM_PROGRAM=tern", "TMUX_PANE=%5", "OSC7577_TOKEN=")
	out = until(t, inner, "reset")
	_, _ = inner.Write([]byte{0x1d})
	out += drainViewer(t, nested, inner, true)
	if strings.Contains(out, "7501;") {
		t.Fatalf("Tern nested status: %q", out)
	}
}

func TestProgramSimultaneousViewers(t *testing.T) {
	i := start(t, isolate(t))
	first, a := launchViewer(t, i)
	second, b := launchViewer(t, i)
	checkResume(t, readRegistration(t, a), first.Process.Pid, i, false)
	checkResume(t, readRegistration(t, b), second.Process.Pid, i, false)
	identityFile(t, axdir.StatePath("hookstate", i.ID), "working")
	for _, terminal := range []*os.File{a, b} {
		out := until(t, terminal, "7501;state=working")
		if strings.Contains(out, "state=clear") || strings.Contains(out, "7577;") || strings.Contains(out, "state=idle") {
			t.Fatalf("concurrent viewer lost its registration: %q", out)
		}
		_, _ = terminal.Write([]byte{0x1d})
	}
	drainViewer(t, first, a, true)
	drainViewer(t, second, b, true)
}

func TestProgramFeedSignals(t *testing.T) {
	isolate(t)
	now := time.Now()
	s := supervisor{info: Info{Started: now.Add(-time.Minute)}}
	s.feed.id = identityA
	s.feed.last = AgentEvent{Phase: "working", At: now.UnixMilli(), Text: "private prompt"}
	p := viewerProgram{}
	var out strings.Builder
	for _, phase := range []string{"working", "tool", "waiting", "error", "idle"} {
		s.feed.last.Phase = phase
		p.report(&out, programStates[s.programPhase(identityA)], true, false)
	}
	if got := out.String(); strings.Count(got, "7501;") != 4 ||
		!strings.Contains(got, "state=working:") || !strings.Contains(got, "state=blocked:") ||
		!strings.Contains(got, "state=error:") || !strings.Contains(got, "state=idle:") ||
		strings.Contains(got, "private") || strings.Contains(got, "title=") || strings.Contains(got, "msg=") {
		t.Fatalf("unexpected feed status: %q", got)
	}
}

func TestProgramSilentNativePhase(t *testing.T) {
	isolate(t)
	now := time.Now()
	s := supervisor{info: Info{Started: now.Add(-5 * time.Minute)}}
	s.feed.id = identityA
	s.feed.last.At = now.Add(-2 * time.Minute).UnixMilli()
	hook := axdir.StatePath("hookstate", identityA)
	identityFile(t, hook, "stop")
	old := now.Add(-3 * time.Minute)
	if err := os.Chtimes(hook, old, old); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ phase, state string }{
		{"working", "working"}, {"tool", "working"}, {"waiting", "blocked"},
	} {
		s.feed.last.Phase = tc.phase
		if got := programStates[s.programPhase(identityA)]; got != tc.state {
			t.Fatalf("silent %s became %q despite an older stop", tc.phase, got)
		}
	}
	if got := s.programPhase(identityB); got != "" {
		t.Fatalf("reported %q from a different Session's wait", got)
	}
	if err := os.Chtimes(hook, now, now); err != nil {
		t.Fatal(err)
	}
	if got := programStates[s.programPhase(identityA)]; got != "idle" {
		t.Fatalf("newer stop left silent wait at %q", got)
	}
	s.info.Started = now.Add(time.Second)
	if got := s.programPhase(identityA); got != "" {
		t.Fatalf("prior run supplied %q to a replacement", got)
	}
}

func TestProgramStreamIsolation(t *testing.T) {
	var paint terminalPaint
	paint.boundary.SetDataSize(16)
	var out strings.Builder
	for _, chunk := range []string{"\x1b]75", "01;state=done:msg=secret", "\a\x1b]7577;argv=bad\x1b\\", "\x1b[6", "n\x1b]52;c;ok\x1b\\\xc3", "\xa9"} {
		out.Write(paint.filter([]byte(chunk)))
		if (chunk == "\xa9" || strings.HasSuffix(chunk, "\\")) != (paint.boundary.State() == parser.GroundState) {
			t.Fatalf("wrong injection boundary after %q", chunk)
		}
	}
	got := out.String()
	if strings.Contains(got, "secret") || strings.Contains(got, "bad") || !strings.HasSuffix(got, "\x1b[6n\x1b]52;c;ok\x1b\\é") {
		t.Fatalf("corrupt or untrusted viewer stream: %q", got)
	}
}

func TestProgramUnknownWaitingAndNoFeedPreserveResume(t *testing.T) {
	t.Run("report state transitions", func(t *testing.T) {
		p := viewerProgram{id: identityA, run: strings.Repeat("a", 32), token: testToken}
		var out strings.Builder

		// Startup with valid ownership and unknown phase registers 7577 without 7501.
		p.report(&out, "", true, false)
		if got := out.String(); strings.Contains(got, "7501;") || !strings.Contains(got, "7577;") || strings.Contains(got, "clear=1") || !p.registered {
			t.Fatalf("unknown startup broke resume or lied idle: %q", got)
		}

		// Waiting and auth states report truthful OSC 7501 without re-registering 7577.
		out.Reset()
		p.report(&out, programStates["waiting"], true, false)
		p.report(&out, programStates["auth"], true, false)
		if got := out.String(); !strings.Contains(got, "7501;state=blocked:app=ax:id=ax") ||
			!strings.Contains(got, "7501;state=blocked:kind=auth:app=ax:id=ax") ||
			strings.Contains(got, "7577;") {
			t.Fatalf("waiting transitions: %q", got)
		}

		// Returning to unknown while still owned clears 7501 without revoking 7577.
		out.Reset()
		p.report(&out, "", true, false)
		if got := out.String(); !strings.Contains(got, "7501;state=clear:id=ax") || strings.Contains(got, "7577;") || !p.registered {
			t.Fatalf("unknown transition revoked valid resume: %q", got)
		}

		// Forced refresh (SIGCONT) while unknown re-registers 7577 without emitting 7501.
		out.Reset()
		p.report(&out, "", true, true)
		if got := out.String(); strings.Contains(got, "7501;") || !strings.Contains(got, "7577;") || strings.Contains(got, "clear=1") {
			t.Fatalf("SIGCONT while unknown: %q", got)
		}

		// Stale or switched owner revokes 7577 and clears any active 7501.
		out.Reset()
		p.report(&out, programStates["working"], true, false)
		out.Reset()
		p.report(&out, "", false, false)
		if got := out.String(); !strings.Contains(got, "7501;state=clear:id=ax") || !strings.Contains(got, "clear=1") || p.registered {
			t.Fatalf("stale probe did not revoke status and resume: %q", got)
		}
	})

	t.Run("programPhase no feed AX_AGENT_FEED=0 and same-ms feed timestamp", func(t *testing.T) {
		spec := isolate(t)
		spec.Format = "pi"
		spec.Env = []string{"AX_AGENT_FEED=0"}
		started := time.Now().UTC().Truncate(time.Millisecond).Add(750 * time.Microsecond)
		s := supervisor{
			spec: spec,
			info: Info{ID: identityA, RunID: strings.Repeat("a", 32), Started: started},
		}
		_ = s.feed.prepare(spec, s.info.RunID, spec.Dir+"/unused.sock")
		if s.feed.source != "" {
			t.Fatalf("AX_AGENT_FEED=0 enabled feed source %q", s.feed.source)
		}
		// No observed feed and no hook -> unknown (""), never idle.
		if got := s.programPhase(identityA); got != "" {
			t.Fatalf("no-feed programPhase = %q, want empty", got)
		}
		// Pre-start hookstate is ignored even when it sits in the same millisecond before Started.
		hook := axdir.StatePath("hookstate", identityA)
		identityFile(t, hook, "failed")
		before := started.Add(-200 * time.Microsecond)
		if err := os.Chtimes(hook, before, before); err != nil {
			t.Fatal(err)
		}
		if got := s.programPhase(identityA); got != "" {
			t.Fatalf("pre-start hook leaked %q", got)
		}
		// Same-millisecond feed timestamp is accepted without letting pre-start hook override it.
		s.feed.id = identityA
		s.feed.last = AgentEvent{Source: "pi", Seq: 1, At: started.UnixMilli(), Phase: "waiting"}
		if got := programStates[s.programPhase(identityA)]; got != "blocked" {
			t.Fatalf("same-ms feed event: got %q, want blocked", got)
		}
		// Newer hookstate after Started supersedes older feed event.
		after := started.Add(time.Second)
		identityFile(t, hook, "auth")
		if err := os.Chtimes(hook, after, after); err != nil {
			t.Fatal(err)
		}
		if got := programStates[s.programPhase(identityA)]; got != "blocked:kind=auth" {
			t.Fatalf("newer auth hookstate: got %q, want blocked:kind=auth", got)
		}
	})

	t.Run("AX_AGENT_FEED=0 keeps 7577 without idle", func(t *testing.T) {
		t.Setenv("AX_AGENT_FEED", "0")
		spec := isolate(t)
		spec.Harness = "omp"
		spec.Format = "omp"
		spec.Env = shell.MergeEnv(os.Environ(), []string{"AX_AGENT_FEED=0"})
		i := start(t, spec)
		if err := live.StartOMP(i.ID, i.PID); err != nil {
			t.Fatal(err)
		}
		identityFile(t, routePath(i.PID), i.ID+"\t"+i.ID)
		cmd, master := launchViewer(t, i, "AX_AGENT_FEED=0")
		out := readRegistration(t, master)
		checkResume(t, out, cmd.Process.Pid, i, false)
		if strings.Contains(out, "7501;") {
			t.Fatalf("AX_AGENT_FEED=0 fabricated OSC 7501: %q", out)
		}
		_, _ = master.Write([]byte{0x1d})
		out = drainViewer(t, cmd, master, true)
		checkResume(t, out, cmd.Process.Pid, i, true)
		if strings.Contains(out, "7501;") {
			t.Fatalf("unexpected OSC 7501 on detach with no observed signal: %q", out)
		}
	})

	t.Run("no feed switch revokes 7577 cleanly", func(t *testing.T) {
		spec := isolate(t)
		spec.Harness = "omp"
		i := start(t, spec)
		if err := live.StartOMP(i.ID, i.PID); err != nil {
			t.Fatal(err)
		}
		path := routePath(i.PID)
		identityFile(t, path, i.ID+"\t"+i.ID)
		cmd, master := launchViewer(t, i)
		reg := readRegistration(t, master)
		checkResume(t, reg, cmd.Process.Pid, i, false)
		if strings.Contains(reg, "7501;") {
			t.Fatalf("unobserved omp startup emitted 7501: %q", reg)
		}
		identityFile(t, path, i.ID+"\t"+identityB)
		cleared := readRegistration(t, master)
		checkResume(t, cleared, cmd.Process.Pid, i, true)
		_, _ = master.Write([]byte{0x1d})
		drainViewer(t, cmd, master, true)
	})
}

func TestProgramCodexRolloutPhasesAndReplacement(t *testing.T) {
	spec := isolatedIdentity(t, "codex")
	base := time.Now().UTC().Truncate(time.Millisecond)
	s := supervisor{
		spec: spec,
		info: Info{ID: identityA, RunID: strings.Repeat("a", 32), Started: base},
	}

	// No rollout yet -> unknown, never default idle.
	if got := s.programPhase(identityA); got != "" {
		t.Fatalf("before rollout: got %q, want empty", got)
	}

	// Sibling rollout must never leak into identityA.
	sibling := spec.Dir + "/.codex/sessions/2026/12/23/rollout-2026-12-23-" + identityB + ".jsonl"
	identityFile(t, sibling, fmt.Sprintf(`{"timestamp":%q,"type":"event_msg","payload":{"type":"task_started"}}`+"\n", base.Add(time.Second).Format(time.RFC3339Nano)))
	if got := s.programPhase(identityA); got != "" {
		t.Fatalf("sibling rollout leaked phase %q", got)
	}

	rollout := spec.Dir + "/.codex/sessions/2026/12/23/rollout-2026-12-23-" + identityA + ".jsonl"
	appendLine := func(line string) {
		t.Helper()
		f, err := os.OpenFile(rollout, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.WriteString(line); err != nil {
			f.Close()
			t.Fatal(err)
		}
		if err := f.Close(); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.MkdirAll(spec.Dir+"/.codex/sessions/2026/12/23", 0700); err != nil {
		t.Fatal(err)
	}

	// Prior-run task_started before supervisor Started -> still unknown.
	appendLine(fmt.Sprintf(`{"timestamp":%q,"type":"session_meta","payload":{"id":%q}}`+"\n", base.Add(-2*time.Minute).Format(time.RFC3339Nano), identityA))
	appendLine(fmt.Sprintf(`{"timestamp":%q,"type":"event_msg","payload":{"type":"task_started"}}`+"\n", base.Add(-time.Minute).Format(time.RFC3339Nano)))
	if got := s.programPhase(identityA); got != "" {
		t.Fatalf("prior-run task_started leaked %q", got)
	}

	// Fresh task_started -> working.
	appendLine(fmt.Sprintf(`{"timestamp":%q,"type":"event_msg","payload":{"type":"task_started"}}`+"\n", base.Add(time.Second).Format(time.RFC3339Nano)))
	if got := programStates[s.programPhase(identityA)]; got != "working" {
		t.Fatalf("after task_started: got %q, want working", got)
	}
	// Cached incremental cursor serves repeated probes without re-parsing.
	offsetAfterStart := s.feed.codex.offset
	if got := programStates[s.programPhase(identityA)]; got != "working" || s.feed.codex.offset != offsetAfterStart {
		t.Fatalf("cached probe drifted: state=%q offset=%d want=%d", got, s.feed.codex.offset, offsetAfterStart)
	}

	// Foreign thread_id event is ignored.
	appendLine(fmt.Sprintf(`{"timestamp":%q,"type":"event_msg","payload":{"type":"task_complete","thread_id":%q}}`+"\n", base.Add(2*time.Second).Format(time.RFC3339Nano), identityB))
	if got := programStates[s.programPhase(identityA)]; got != "working" {
		t.Fatalf("foreign thread_id ended active turn: %q", got)
	}

	// Overlapping request_user_input waits until the last pending call is answered.
	appendLine(fmt.Sprintf(`{"timestamp":%q,"type":"response_item","payload":{"type":"function_call","name":"request_user_input","call_id":"q1"}}`+"\n", base.Add(3*time.Second).Format(time.RFC3339Nano)))
	if got := programStates[s.programPhase(identityA)]; got != "blocked" {
		t.Fatalf("request_user_input: got %q, want blocked", got)
	}
	appendLine(fmt.Sprintf(`{"timestamp":%q,"type":"response_item","payload":{"type":"function_call","name":"request_user_input","call_id":"q2"}}`+"\n", base.Add(4*time.Second).Format(time.RFC3339Nano)))
	appendLine(fmt.Sprintf(`{"timestamp":%q,"type":"response_item","payload":{"type":"function_call_output","call_id":"q2"}}`+"\n", base.Add(5*time.Second).Format(time.RFC3339Nano)))
	if got := programStates[s.programPhase(identityA)]; got != "blocked" {
		t.Fatalf("partial answer cleared wait early: %q", got)
	}
	appendLine(fmt.Sprintf(`{"timestamp":%q,"type":"response_item","payload":{"type":"function_call_output","call_id":"q1"}}`+"\n", base.Add(6*time.Second).Format(time.RFC3339Nano)))
	if got := programStates[s.programPhase(identityA)]; got != "working" {
		t.Fatalf("final answer did not resume working: %q", got)
	}

	// Partial trailing line without newline is retried cleanly once completed.
	completeRec := fmt.Sprintf(`{"timestamp":%q,"type":"event_msg","payload":{"type":"task_complete"}}`, base.Add(7*time.Second).Format(time.RFC3339Nano))
	appendLine(completeRec[:len(completeRec)-5])
	if got := programStates[s.programPhase(identityA)]; got != "working" {
		t.Fatalf("incomplete record changed state: %q", got)
	}
	appendLine(completeRec[len(completeRec)-5:] + "\n")
	if got := programStates[s.programPhase(identityA)]; got != "idle" {
		t.Fatalf("task_complete: got %q, want idle", got)
	}

	// Failure maps to error.
	appendLine(fmt.Sprintf(`{"timestamp":%q,"type":"event_msg","payload":{"type":"turn_failed"}}`+"\n", base.Add(8*time.Second).Format(time.RFC3339Nano)))
	if got := programStates[s.programPhase(identityA)]; got != "error" {
		t.Fatalf("turn_failed: got %q, want error", got)
	}

	// Replacement run with newer Started does not inherit prior run state.
	s.info.Started = base.Add(10 * time.Second)
	if got := s.programPhase(identityA); got != "" {
		t.Fatalf("replacement run inherited %q", got)
	}

	// Rewritten rollout whose session_meta belongs to another ID is rejected.
	if err := os.WriteFile(rollout, []byte(fmt.Sprintf(
		`{"timestamp":%q,"type":"session_meta","payload":{"id":%q}}`+"\n"+
			`{"timestamp":%q,"type":"event_msg","payload":{"type":"task_started"}}`+"\n",
		base.Add(11*time.Second).Format(time.RFC3339Nano), identityB,
		base.Add(12*time.Second).Format(time.RFC3339Nano),
	)), 0600); err != nil {
		t.Fatal(err)
	}
	if got := s.programPhase(identityA); got != "" {
		t.Fatalf("mismatched session_meta leaked %q", got)
	}
}

func TestProgramCodexExactIdentityRewriteAndBoundedScans(t *testing.T) {
	t.Run("same-inode same-size rewrite clears stale phase", func(t *testing.T) {
		spec := isolatedIdentity(t, "codex")
		base := time.Now().UTC().Truncate(time.Millisecond)
		s := supervisor{
			spec: spec,
			info: Info{ID: identityA, RunID: strings.Repeat("a", 32), Started: base},
		}
		rollout := filepath.Join(spec.Dir, ".codex", "sessions", "2026", "12", "23", "rollout-2026-12-23-"+identityA+".jsonl")
		if err := os.MkdirAll(filepath.Dir(rollout), 0700); err != nil {
			t.Fatal(err)
		}
		metaLine := fmt.Sprintf(`{"timestamp":%q,"type":"session_meta","payload":{"id":%q}}`+"\n", base.Format(time.RFC3339Nano), identityA)
		workingLine := fmt.Sprintf(`{"timestamp":%q,"type":"event_msg","payload":{"type":"task_started"}}`+"\n", base.Add(time.Second).Format(time.RFC3339Nano))
		idleLine := fmt.Sprintf(`{"timestamp":%q,"type":"event_msg","payload":{"type":"task_complete"}}`+"\n", base.Add(2*time.Second).Format(time.RFC3339Nano))
		// Pad both bodies to the exact same byte length.
		targetLen := max(len(metaLine)+len(workingLine), len(metaLine)+len(idleLine)) + 16
		pad := func(body string) []byte {
			extra := targetLen - len(body)
			return []byte(body[:len(body)-1] + strings.Repeat(" ", extra) + "\n")
		}
		rewriteInPlace := func(data []byte, mtime time.Time) os.FileInfo {
			t.Helper()
			f, err := os.OpenFile(rollout, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0600)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := f.Write(data); err != nil {
				f.Close()
				t.Fatal(err)
			}
			if err := f.Close(); err != nil {
				t.Fatal(err)
			}
			if err := os.Chtimes(rollout, mtime, mtime); err != nil {
				t.Fatal(err)
			}
			fi, err := os.Lstat(rollout)
			if err != nil {
				t.Fatal(err)
			}
			return fi
		}

		fi1 := rewriteInPlace(pad(metaLine+workingLine), base.Add(time.Second))
		if got := programStates[s.programPhase(identityA)]; got != "working" {
			t.Fatalf("initial working: got %q", got)
		}
		if s.feed.codex.offset != fi1.Size() {
			t.Fatalf("expected offset==size (%d vs %d)", s.feed.codex.offset, fi1.Size())
		}

		// Same inode, exact same byte size, newer mtime -> must detect rewrite and update to idle.
		fi2 := rewriteInPlace(pad(metaLine+idleLine), base.Add(3*time.Second))
		if !os.SameFile(fi1, fi2) || fi1.Size() != fi2.Size() {
			t.Fatalf("fixture did not preserve inode/size: same=%t size=%d->%d", os.SameFile(fi1, fi2), fi1.Size(), fi2.Size())
		}
		if got := programStates[s.programPhase(identityA)]; got != "idle" {
			t.Fatalf("same-inode same-size rewrite retained stale phase %q", got)
		}
		scansAfterRewrite := s.feed.codex.scans
		if got := programStates[s.programPhase(identityA)]; got != "idle" || s.feed.codex.scans != scansAfterRewrite {
			t.Fatalf("unchanged file rescanned: state=%q scans=%d want=%d", got, s.feed.codex.scans, scansAfterRewrite)
		}

		// Same-inode same-size rewrite removing session_meta must drop phase to unknown ("").
		noMeta := pad(workingLine)
		fi3 := rewriteInPlace(noMeta, base.Add(4*time.Second))
		if !os.SameFile(fi1, fi3) || fi1.Size() != fi3.Size() {
			t.Fatalf("fixture did not preserve inode/size for missing-meta rewrite")
		}
		if got := s.programPhase(identityA); got != "" {
			t.Fatalf("missing session_meta rewrite retained stale phase %q", got)
		}
	})

	t.Run("exact identity rejects substring prefix and missing session_meta", func(t *testing.T) {
		spec := isolatedIdentity(t, "codex")
		customDir := filepath.Join(spec.Dir, "custom")
		if err := os.MkdirAll(customDir, 0700); err != nil {
			t.Fatal(err)
		}
		cfgBody := fmt.Sprintf("auto_stores = false\n[[harness]]\nname = 'codex'\nformat = 'codex'\nglob = [%q]\n", filepath.Join(customDir, "*.jsonl"))
		if err := os.WriteFile(os.Getenv("AX_CONFIG"), []byte(cfgBody), 0600); err != nil {
			t.Fatal(err)
		}
		base := time.Now().UTC().Truncate(time.Millisecond)
		eventLine := fmt.Sprintf(`{"timestamp":%q,"type":"event_msg","payload":{"type":"task_started"}}`+"\n", base.Add(time.Second).Format(time.RFC3339Nano))

		// Substring, prefix, and non-rollout suffix filenames must never be matched.
		identityFile(t, filepath.Join(customDir, "other-"+identityA+"-extra.jsonl"), eventLine)
		identityFile(t, filepath.Join(customDir, identityA+"-suffix.jsonl"), eventLine)
		identityFile(t, filepath.Join(customDir, "other-"+identityA+".jsonl"), eventLine)
		s := supervisor{
			spec: spec,
			info: Info{ID: identityA, RunID: strings.Repeat("a", 32), Started: base},
		}
		if got := s.programPhase(identityA); got != "" {
			t.Fatalf("substring/prefix filename matched: %q", got)
		}

		// Exact filename without session_meta (missing identity) must NOT match and must NOT repeat-scan.
		exact := filepath.Join(customDir, identityA+".jsonl")
		identityFile(t, exact, eventLine)
		if got := s.programPhase(identityA); got != "" {
			t.Fatalf("missing session_meta promoted as match: %q", got)
		}
		scans := s.feed.codex.scans
		for range 3 {
			if got := s.programPhase(identityA); got != "" {
				t.Fatalf("missing session_meta changed: %q", got)
			}
		}
		if s.feed.codex.scans != scans {
			t.Fatalf("missing session_meta repeat-scanned: got %d want %d", s.feed.codex.scans, scans)
		}

		// Empty session_meta.id must NOT match either.
		identityFile(t, exact, fmt.Sprintf(`{"timestamp":%q,"type":"session_meta","payload":{"id":""}}`+"\n", base.Format(time.RFC3339Nano))+eventLine)
		if err := os.Chtimes(exact, base.Add(2*time.Second), base.Add(2*time.Second)); err != nil {
			t.Fatal(err)
		}
		if got := s.programPhase(identityA); got != "" {
			t.Fatalf("empty session_meta.id matched: %q", got)
		}

		// Exact filename + exact session_meta.id matches.
		identityFile(t, exact, fmt.Sprintf(`{"timestamp":%q,"type":"session_meta","payload":{"id":%q}}`+"\n", base.Format(time.RFC3339Nano), identityA)+eventLine)
		if err := os.Chtimes(exact, base.Add(3*time.Second), base.Add(3*time.Second)); err != nil {
			t.Fatal(err)
		}
		if got := programStates[s.programPhase(identityA)]; got != "working" {
			t.Fatalf("exact identity did not match: %q", got)
		}
	})

	t.Run("bounded repeat scans for partial and oversized lines", func(t *testing.T) {
		spec := isolatedIdentity(t, "codex")
		base := time.Now().UTC().Truncate(time.Millisecond)
		s := supervisor{
			spec: spec,
			info: Info{ID: identityA, RunID: strings.Repeat("a", 32), Started: base},
		}
		rollout := filepath.Join(spec.Dir, ".codex", "sessions", "2026", "12", "23", "rollout-2026-12-23-"+identityA+".jsonl")
		if err := os.MkdirAll(filepath.Dir(rollout), 0700); err != nil {
			t.Fatal(err)
		}
		appendBytes := func(data []byte) {
			t.Helper()
			f, err := os.OpenFile(rollout, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := f.Write(data); err != nil {
				f.Close()
				t.Fatal(err)
			}
			if err := f.Close(); err != nil {
				t.Fatal(err)
			}
		}

		// Initial valid record + partial trailing line (no newline).
		appendBytes([]byte(fmt.Sprintf(
			`{"timestamp":%q,"type":"session_meta","payload":{"id":%q}}`+"\n"+
				`{"timestamp":%q,"type":"event_msg","payload":{"type":"task_started"}}`+"\n"+
				`{"timestamp":%q,"type":"event_msg"`,
			base.Format(time.RFC3339Nano), identityA,
			base.Add(time.Second).Format(time.RFC3339Nano),
			base.Add(2*time.Second).Format(time.RFC3339Nano),
		)))
		if got := programStates[s.programPhase(identityA)]; got != "working" {
			t.Fatalf("with partial tail: got %q, want working", got)
		}
		scansPartial := s.feed.codex.scans
		for range 4 {
			if got := programStates[s.programPhase(identityA)]; got != "working" {
				t.Fatalf("unchanged partial tail drifted: %q", got)
			}
		}
		if s.feed.codex.scans != scansPartial {
			t.Fatalf("unchanged partial line repeat-scanned: got %d want %d", s.feed.codex.scans, scansPartial)
		}

		// Turn the partial line into an oversized (>2 MiB) line without newline yet.
		huge := make([]byte, (2<<20)+4096)
		for i := range huge {
			huge[i] = 'a'
		}
		appendBytes(huge)
		if got := programStates[s.programPhase(identityA)]; got != "working" {
			t.Fatalf("oversized partial line: got %q, want working", got)
		}
		fiAfterHuge, err := os.Lstat(rollout)
		if err != nil {
			t.Fatal(err)
		}
		if !s.feed.codex.discardLine || s.feed.codex.offset != fiAfterHuge.Size() {
			t.Fatalf("oversized partial line did not advance discard offset: discard=%t offset=%d size=%d", s.feed.codex.discardLine, s.feed.codex.offset, fiAfterHuge.Size())
		}
		scansHuge := s.feed.codex.scans
		for range 4 {
			if got := programStates[s.programPhase(identityA)]; got != "working" {
				t.Fatalf("unchanged oversized line drifted: %q", got)
			}
		}
		if s.feed.codex.scans != scansHuge {
			t.Fatalf("unchanged oversized line repeat-scanned: got %d want %d", s.feed.codex.scans, scansHuge)
		}

		// Appending more bytes to the oversized line advances offset without re-reading the >2 MiB prefix.
		appendBytes([]byte("more-oversized-bytes"))
		if got := programStates[s.programPhase(identityA)]; got != "working" {
			t.Fatalf("continued oversized line: got %q, want working", got)
		}
		fiAfterMore, err := os.Lstat(rollout)
		if err != nil {
			t.Fatal(err)
		}
		if !s.feed.codex.discardLine || s.feed.codex.offset != fiAfterMore.Size() {
			t.Fatalf("continued oversized line did not advance offset: discard=%t offset=%d size=%d", s.feed.codex.discardLine, s.feed.codex.offset, fiAfterMore.Size())
		}

		// Completing the oversized line with '\n' followed by task_complete resumes normal parsing.
		appendBytes([]byte("\n" + fmt.Sprintf(`{"timestamp":%q,"type":"event_msg","payload":{"type":"task_complete"}}`+"\n", base.Add(5*time.Second).Format(time.RFC3339Nano))))
		if got := programStates[s.programPhase(identityA)]; got != "idle" || s.feed.codex.discardLine {
			t.Fatalf("post-oversized task_complete: state=%q discard=%t", got, s.feed.codex.discardLine)
		}
	})
}
