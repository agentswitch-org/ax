package app

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"testing"

	"github.com/agentswitch-org/ax/internal/axdir"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/live"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/service"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/google/uuid"
)

func TestOMPNewAndNativeLaunch(t *testing.T) {
	home := isolate(t)
	old := execNativeFn
	t.Cleanup(func() { execNativeFn = old })
	var id string
	var plan nativeCommand
	execNativeFn = func(key string, p nativeCommand) error { id, plan = key, p; return nil }
	a := App{find: scriptedFinder{chooseItem: "omp", dir: home}, dirs: staticDirs{home}}
	args := []string{"--model", "local/example", "two words"}
	check := func() {
		t.Helper()
		plan.Argv = plannedArgv(t, plan, true)
		if uuid.Validate(id) != nil || !slices.Equal(plan.Argv, append([]string{"omp", "--session-id", id}, args...)) {
			t.Fatalf("launch %s: %+v", id, plan)
		}
	}
	a.LaunchNative("omp", args)
	check()
	original := id
	if err := a.newLocalSession("", false, args, sessionDestination{}); err != nil {
		t.Fatal(err)
	}
	check()
	if id == original || plan.Dir != home {
		t.Fatalf("new Session %s in %q", id, plan.Dir)
	}
	placed := id
	t.Setenv("AX_SESSION_ID", placed)
	if err := ExecOMPLaunch(config.Default(), append([]string{placed}, args...)); err != nil {
		t.Fatal(err)
	}
	check()
	if id != placed {
		t.Fatal("child replaced the placed Session ID")
	}
	if err := ExecOMPLaunch(config.Default(), []string{original}); err == nil {
		t.Fatal("accepted a mismatched launch identity")
	}
	if err := prepareOMPRoute(&plan); err != nil {
		t.Fatal(err)
	}
	if plan.Argv[3] != "--extension" || !slices.Equal(plan.Argv[5:], args) {
		t.Fatalf("extension displaced user arguments: %q", plan.Argv)
	}
	info, err := os.Stat(plan.Argv[4])
	if err != nil || !info.Mode().IsRegular() {
		t.Fatalf("missing extension file: %v, %v", info, err)
	}
	if runtime.GOOS != "windows" && info.Mode().Perm()&0077 != 0 {
		t.Fatalf("nonprivate extension: %v", info.Mode())
	}
}

func TestOMPReopenRequiresInstrumentedInteractiveParent(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ax", "omp-tui", "route.ts")
	file := filepath.Join(t.TempDir(), "saved session.jsonl")
	for _, flag := range []string{"--restore", "--resume"} {
		args := []string{"omp", flag, file, "--extension", path}
		if !ompReopenArgs(args, path) {
			t.Fatalf("rejected %v", args)
		}
		for _, bad := range [][]string{
			args[:3],
			{"sh", flag, file, "--extension", path},
			{"omp", flag, "relative.jsonl", "--extension", path},
			{"omp", "--session-id", file, "--extension", path},
			{"omp", "--", flag, file, "--extension", path},
			{"omp", flag, file, "--extension", filepath.Join(t.TempDir(), "omp-tui", "route.ts")},
			append(args, "--print"),
			append(args, "--no-tools"),
			append(args, "--mode=rpc"),
			append(args, "-e", path),
		} {
			if ompReopenArgs(bad, path) {
				t.Fatalf("accepted unverified reopen: %q", bad)
			}
		}
	}
}

func TestOMPRouteRefresh(t *testing.T) {
	home := isolate(t)
	path := axdir.StatePath("omp-tui", "route.ts")
	if err := RefreshOMPRoute(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("refresh provisioned an extension before first launch")
	}
	axdir.State("omp-tui")
	if err := os.WriteFile(path, []byte("old extension"), 0600); err != nil {
		t.Fatal(err)
	}
	exe := filepath.Join(home, "installed ax", "ax")
	if err := writeOMPRoute(path, exe); err != nil {
		t.Fatal(err)
	}
	before, err := os.Stat(path)
	if err != nil || before.Size() <= int64(len(ompRouteExtension)) {
		t.Fatalf("missing installed reopen configuration: %v, %v", before, err)
	}
	for _, binary := range []string{exe, ""} {
		if err := writeOMPRoute(path, binary); err != nil {
			t.Fatal(err)
		}
		if after, err := os.Stat(path); err != nil || !os.SameFile(before, after) {
			t.Fatalf("unchanged refresh or temporary launch displaced installed extension: %v", err)
		}
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, err = f.WriteString("throw new Error('not the AX extension')\n")
	if closeErr := f.Close(); err != nil || closeErr != nil {
		t.Fatal(err, closeErr)
	}
	if err := writeOMPRoute(path, ""); err != nil {
		t.Fatal(err)
	}
	if after, err := os.Stat(path); err != nil || after.Size() != int64(len(ompRouteExtension)) {
		t.Fatalf("expected a clean extension after tampering: %v, %v", after, err)
	}
	if runtime.GOOS != "windows" {
		if err := os.Chmod(path, 0644); err != nil {
			t.Fatal(err)
		}
		if err := installOMPRoute(path, false); err != nil {
			t.Fatal(err)
		}
		if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0600 {
			t.Fatalf("matching extension not made private: %v, %v", info, err)
		}
		other := filepath.Join(home, "other")
		if err := os.Rename(path, other); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(other, path); err != nil {
			t.Fatal(err)
		}
		if err := RefreshOMPRoute(); err == nil {
			t.Fatal("followed a symlink in place of the installed extension")
		}
	}
}

func TestOMPRejectsFocusAndScreenOfReplacement(t *testing.T) {
	home := isolate(t)
	id := uuid.NewString()
	release, err := live.ClaimOMP(id)
	if err != nil {
		t.Fatal(err)
	}
	release()
	cfg := config.Default()
	m := &killMux{}
	m.panes = []mux.Pane{{ID: "%2", Locator: "fixture:1.0", Cmd: "cat", Tag: id, Cwd: home}}
	a := App{mux: m}
	saved := session.Session{Details: session.Details{ID: id, Harness: "omp", Dir: home}}
	batch := service.OpenBatch{Config: cfg, Mux: m, Sessions: []session.Session{saved}}
	if got, err := batch.Target(saved, ""); err != nil {
		t.Fatal(err)
	} else if got != "" {
		t.Fatalf("stale tag selected %q", got)
	}
	for _, state := range []string{os.Getenv("XDG_STATE_HOME"), t.TempDir()} {
		t.Setenv("XDG_STATE_HOME", state)
		if _, ok := a.readLivePaneFallback(cfg, id); ok {
			t.Fatal("read replacement screen as an unsaved omp Session")
		}
	}
}

func TestOMPKillRejectsReplacedPane(t *testing.T) {
	home := isolate(t)
	const id = "10000000-0000-4000-8000-000000000001"
	for _, saved := range []bool{false, true} {
		rows := []session.Session{}
		if saved {
			rows = append(rows, session.Session{Details: session.Details{ID: id, Harness: "omp", Dir: home}})
		}
		for _, binding := range []string{"", id} {
			m := &killMux{}
			m.panes = []mux.Pane{{
				ID: "%1", Locator: "test:1.0", Cmd: "cat", Cwd: home, Tag: id, SessionID: binding,
				Location: mux.Location{SessionID: "$1", WindowID: "@1"},
			}}
			err := service.New(service.Options{Mux: m}).KillLocal(t.Context(), config.Default(), rows, id)
			if err == nil || len(m.closed) != 0 {
				t.Fatalf("saved=%t binding=%q: err=%v closed=%v", saved, binding, err, m.closed)
			}
		}
	}
}

type ompAttachMux struct {
	recordingWindowMux
	scope string
}

func (m *ompAttachMux) Inventory() (mux.Inventory, error) {
	return mux.Inventory{Scope: m.scope, Complete: true, Panes: m.Panes()}, nil
}

func TestAttachPreSaveOMPFocusesViaInventory(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("omp route uses Unix process birth tokens")
	}
	home := isolate(t)
	for _, k := range []string{"SSH_TTY", "TMUX", "ZELLIJ", "HERDR_SOCKET", "HC_TERMINAL_ID", "TERN_PANE", "TERN_PANE_SOCKET", "TERM_PROGRAM"} {
		t.Setenv(k, "")
	}
	pid := os.Getpid()
	if live.ProcessStartedAt(pid).IsZero() {
		t.Skip("requires process birth tokens")
	}
	const (
		launchID = "10000000-0000-4000-8000-000000000041"
		activeID = "10000000-0000-4000-8000-000000000042"
	)
	ompDir := axdir.State("omp-tui")
	if err := live.StartOMP(launchID, pid); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ompDir, fmt.Sprint(pid)), []byte(launchID+"\t"+activeID), 0600); err != nil {
		t.Fatal(err)
	}
	loc := mux.Location{Instance: "tern:win1", SessionID: "1", WindowID: "2"}
	m := &ompAttachMux{
		scope: "tern:win1",
		recordingWindowMux: recordingWindowMux{
			panes: []mux.Pane{{
				ID:              "tern:win1-3",
				Locator:         "tern:win1-3",
				PID:             pid,
				Agent:           "omp",
				Cmd:             "omp",
				Cwd:             home,
				SessionID:       activeID,
				SessionVerified: true,
				Location:        loc,
			}},
		},
	}
	expectExit(t, -1)
	(App{mux: m}).Attach([]string{activeID})
	if !slices.Equal(m.focuses, []string{"tern:win1-3"}) {
		t.Fatalf("expected pre-save omp attach to focus Tern pane, focuses=%v", m.focuses)
	}

	// Stale launch UUID after /new must not focus the pane.
	expectExit(t, 1)
	(App{mux: m}).Attach([]string{launchID})
	if len(m.focuses) != 1 {
		t.Fatalf("stale launch ID focused pane: %v", m.focuses)
	}
}

func TestEmbeddedRouteExtensionsStandalone(t *testing.T) {
	for name, src := range map[string][]byte{
		"piRouteExtension":  piRouteExtension,
		"ompRouteExtension": ompRouteExtension,
	} {
		if bytes.Contains(src, []byte("../agentfeed.ts")) || bytes.Contains(src, []byte("../media_stage.ts")) {
			t.Fatalf("%s retained relative source imports", name)
		}
	}

	node, err := exec.LookPath("node")
	if err != nil || exec.Command(node, "--experimental-strip-types", "--version").Run() != nil {
		t.Skip("Node with TypeScript stripping required")
	}

	root := t.TempDir()
	piPath := filepath.Join(root, "pi-only", "route.ts")
	ompPath := filepath.Join(root, "omp-only", "route.ts")
	if err := os.MkdirAll(filepath.Dir(piPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(ompPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(piPath, piRouteExtension, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := writeOMPRoute(ompPath, filepath.Join(root, "bin", "ax")); err != nil {
		t.Fatal(err)
	}

	home := filepath.Join(root, "home")
	work := filepath.Join(home, "Documents", "proj")
	stateDir := filepath.Join(root, "state")
	if err := os.MkdirAll(work, 0o700); err != nil {
		t.Fatal(err)
	}
	pngBytes := []byte("\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDRstandalone")
	imgPath := filepath.Join(work, "chart.png")
	if err := os.WriteFile(imgPath, pngBytes, 0o600); err != nil {
		t.Fatal(err)
	}

	cfgJSON, err := json.Marshal(map[string]string{
		"piPath":   piPath,
		"ompPath":  ompPath,
		"home":     home,
		"work":     work,
		"imgPath":  imgPath,
		"stateDir": stateDir,
	})
	if err != nil {
		t.Fatal(err)
	}

	const script = `
import assert from 'node:assert/strict';
import { existsSync, mkdirSync, readFileSync, writeFileSync } from 'node:fs';
import { join } from 'node:path';
import { pathToFileURL } from 'node:url';

const cfg = JSON.parse(process.argv[1]);
const piMod = await import(pathToFileURL(cfg.piPath).href);
const ompMod = await import(pathToFileURL(cfg.ompPath).href);

// Both standalone embedded copies expose and run shared media staging with zero relative imports.
for (const [name, mod, sid] of [['pi', piMod, 'pi-standalone-1'], ['omp', ompMod, 'omp-standalone-1']]) {
  const texts = mod.collectMessageTexts([{ role: 'assistant', content: [{ type: 'text', text: '![Chart](chart.png)' }] }]);
  const res = mod.stageMediaFromTexts({ sessionId: sid, cwd: cfg.work, texts, home: cfg.home, stateDir: cfg.stateDir, platform: 'darwin' });
  assert.deepEqual(res, { staged: 1, skipped: 0 }, name);
  const dest = join(cfg.stateDir, 'ax', 'session-media', mod.sharedMediaKey(sid, cfg.imgPath));
  assert.equal(existsSync(dest), true, name + ' staged file');
  assert.deepEqual(JSON.parse(readFileSync(dest + '.meta', 'utf8')), { session_id: sid, path: cfg.imgPath }, name + ' meta');
}

// Distinct Pi vs OMP lifecycle hooks remain isolated in the standalone bundles.
const ompDir = join(cfg.stateDir, 'omp-rt');
mkdirSync(ompDir, { recursive: true });
process.env.XDG_STATE_HOME = cfg.stateDir;
process.env.HOME = cfg.home;
process.env.AX_SESSION_ID = '11111111-1111-4111-8111-111111111111';
process.env.AX_OMP_ROUTE_DIR = ompDir;

const piEvents = new Map();
piMod.default({ on(ev, fn) { piEvents.set(ev, fn); } });
assert.equal(piEvents.has('message_end'), true, 'pi message_end');
assert.equal(piEvents.has('session_before_switch'), false, 'pi must not hook session_before_switch');
piEvents.get('session_start')({}, { mode: 'tui', sessionManager: { getSessionId: () => 'pi-live', getSessionFile: () => '', getEntries: () => [] } });
assert.equal(readFileSync(join(cfg.stateDir, 'ax', 'pi-tui', String(process.pid)), 'utf8'), '11111111-1111-4111-8111-111111111111\tpi-live');
piEvents.get('session_shutdown')({ reason: 'quit' });
assert.equal(existsSync(join(cfg.stateDir, 'ax', 'pi-tui', String(process.pid))), false);

const ompEvents = new Map();
ompMod.default({ on(ev, fn) { ompEvents.set(ev, fn); } });
assert.equal(ompEvents.has('session_before_switch'), true, 'omp session_before_switch');
assert.equal(ompEvents.has('session_switch'), true, 'omp session_switch');
assert.equal(ompEvents.has('message_end'), false, 'omp must not hook pi message_end');
ompEvents.get('session_start')({}, { hasUI: true, agent: { kind: 'main' }, sessionManager: { getSessionId: () => 'omp-live' } });
assert.equal(readFileSync(join(ompDir, String(process.pid)), 'utf8'), '11111111-1111-4111-8111-111111111111\tomp-live');
ompEvents.get('session_before_switch')();
assert.equal(existsSync(join(ompDir, String(process.pid))), false);
const probe = join(ompDir, String(process.pid));
writeFileSync(probe + '.check', 'probe-id');
const idle = {
  hasUI: true, agent: { kind: 'main' },
  sessionManager: { getSessionId: () => 'active', getSessionFile: () => 'history' },
  ui: { getEditorText: () => '' }, isIdle: () => true, hasPendingMessages: () => false,
  getPendingToolApprovals: () => [], getPendingPlanReview: () => undefined,
  getAsyncJobSnapshot: () => ({running: [], delivery: {queued: 0, delivering: false}}),
};
for (const override of [null, {ui: {getEditorText: () => 'unsaved'}}, {isIdle: () => false},
    {hasPendingMessages: () => true}, {getPendingToolApprovals: () => [{}]}, {getPendingPlanReview: () => ({})},
    {getAsyncJobSnapshot: () => ({running: [{}], delivery: {queued: 0, delivering: false}})}]) {
  ompEvents.get('session_start')({}, {...idle, ...override});
  assert.deepEqual(JSON.parse(readFileSync(probe + '.checked', 'utf8')), {nonce: 'probe-id', idle: !override, id: 'active', file: 'history'});
  ompEvents.get('session_before_switch')();
}

if (process.platform === 'darwin') {
  for (const [name, events, mod, sid] of [
    ['pi', piEvents, piMod, 'pi-hook-sid'],
    ['omp', ompEvents, ompMod, 'omp-hook-sid'],
  ]) {
    events.get('turn_end')({ message: { content: '![Chart](chart.png)' }, toolResults: [] }, { cwd: cfg.work, sessionManager: { getSessionId: () => sid } });
    assert.equal(existsSync(join(cfg.stateDir, 'ax', 'session-media', mod.sharedMediaKey(sid, cfg.imgPath))), true, name + ' turn_end staged');
  }
}
`
	cmd := exec.Command(node, "--experimental-strip-types", "--input-type=module", "-e", script, string(cfgJSON))
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("standalone route extension test failed: %v\n%s", err, out)
	}
}
