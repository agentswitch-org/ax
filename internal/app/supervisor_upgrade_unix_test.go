//go:build unix

package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/axdir"
	"github.com/agentswitch-org/ax/internal/broker"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/harness"
	"github.com/agentswitch-org/ax/internal/live"
	"github.com/agentswitch-org/ax/internal/service"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/state"
	"github.com/google/uuid"
)

type syntheticClaudeFixture struct {
	home       string
	dir        string
	storeRoot  string
	transcript string
	logFile    string
	binPath    string
	id         string
	cfg        config.Config
	harness    config.Harness
}

var (
	fakeHarnessBuildOnce sync.Once
	fakeHarnessBinData   []byte
	fakeHarnessBuildErr  error
)

const fakeHarnessSource = `package main

import (
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

func main() {
	if logPath := os.Getenv("AX_FAKE_HARNESS_LOG"); logPath != "" {
		f, err := os.OpenFile(logPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
		if err == nil {
			var b strings.Builder
			fmt.Fprintf(&b, "PID=%d ARGV=", os.Getpid())
			for _, a := range os.Args[1:] {
				fmt.Fprintf(&b, "[%s]", a)
			}
			b.WriteByte('\n')
			_, _ = f.WriteString(b.String())
			_ = f.Close()
		}
	}
	if len(os.Args) > 1 && os.Args[1] == "session" {
		id := os.Getenv("AX_FAKE_SESSION_ID")
		if leaseFile := os.Getenv("AX_FAKE_OMP_LEASE_FILE"); leaseFile != "" {
			if _, err := os.Stat(leaseFile); err == nil {
				fmt.Printf("{\"held\":[%q],\"unknown\":[]}\n", id)
				return
			}
		}
		fmt.Println("{\"held\":[],\"unknown\":[]}")
		return
	}
	var regPath string
	if sessDir := os.Getenv("AX_FAKE_CLAUDE_SESSIONS"); sessDir != "" {
		id := os.Getenv("AX_FAKE_SESSION_ID")
		regPath = filepath.Join(sessDir, fmt.Sprintf("%d.json", os.Getpid()))
		payload := fmt.Sprintf("{\"pid\":%d,\"sessionId\":%q,\"startedAt\":%d}\n", os.Getpid(), id, time.Now().UnixMilli()+50)
		_ = os.WriteFile(regPath, []byte(payload), 0o600)
	}
	var leasePath string
	if lp := os.Getenv("AX_FAKE_OMP_LEASE_FILE"); lp != "" {
		leasePath = lp
		_ = os.WriteFile(leasePath, []byte("held"), 0o600)
		// Publish only after __ax_child registered the owner and cleared
		// stale routes, just as the real OMP extension does on startup.
		dir := os.Getenv("AX_OMP_ROUTE_DIR")
		id := os.Getenv("AX_FAKE_SESSION_ID")
		path := filepath.Join(dir, fmt.Sprint(os.Getpid()))
		if dir == "" || os.WriteFile(path+".tmp", []byte(id+"\t"+id), 0o600) != nil || os.Rename(path+".tmp", path) != nil {
			os.Exit(1)
		}
	}
	stty := exec.Command("/bin/stty", "raw", "-echo")
	stty.Stdin = os.Stdin
	_ = stty.Run()
	_, _ = os.Stdout.WriteString("\x1b[?2004hREADY\n")
	sig := make(chan os.Signal, 2)
	signal.Notify(sig, syscall.SIGTERM, syscall.SIGINT)
	<-sig
	if regPath != "" {
		_ = os.Remove(regPath)
	}
	if leasePath != "" {
		_ = os.Remove(leasePath)
	}
}
`

func installFakeHarnessBinary(t *testing.T, dst string) {
	t.Helper()
	fakeHarnessBuildOnce.Do(func() {
		dir, err := os.MkdirTemp("", "ax-fake-harness-*")
		if err != nil {
			fakeHarnessBuildErr = err
			return
		}
		defer os.RemoveAll(dir)
		src := filepath.Join(dir, "main.go")
		bin := filepath.Join(dir, "harness")
		if err := os.WriteFile(src, []byte(fakeHarnessSource), 0o600); err != nil {
			fakeHarnessBuildErr = err
			return
		}
		cmd := exec.Command("go", "build", "-o", bin, src)
		if out, err := cmd.CombinedOutput(); err != nil {
			fakeHarnessBuildErr = fmt.Errorf("build fake harness: %v: %s", err, out)
			return
		}
		fakeHarnessBinData, fakeHarnessBuildErr = os.ReadFile(bin)
	})
	if fakeHarnessBuildErr != nil {
		t.Fatal(fakeHarnessBuildErr)
	}
	if err := os.WriteFile(dst, fakeHarnessBinData, 0o700); err != nil {
		t.Fatal(err)
	}
}

// setupSyntheticClaude creates a private offline Claude harness fixture whose
// executable puts its PTY in raw + bracketed-paste mode, writes Claude's
// native PID registration file for supervised identity proof, records every
// invocation's argv, and exits cleanly on SIGTERM.
func setupSyntheticClaude(t *testing.T, extraArgs ...string) (syntheticClaudeFixture, broker.Info) {
	t.Helper()
	home := isolate(t)
	dir := filepath.Join(home, "project")
	storeRoot := filepath.Join(home, ".claude")
	projDir := filepath.Join(storeRoot, "projects", "-project")
	binDir := filepath.Join(home, "bin")
	for _, d := range []string{dir, projDir, filepath.Join(storeRoot, "sessions"), binDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	id := uuid.NewString()
	transcript := filepath.Join(projDir, id+".jsonl")
	transcriptBody := fmt.Sprintf("{\"type\":\"user\",\"sessionId\":%q,\"cwd\":%q,\"timestamp\":\"2026-01-01T00:00:00Z\",\"message\":{\"role\":\"user\",\"content\":\"hello\"}}\n", id, dir)
	if err := os.WriteFile(transcript, []byte(transcriptBody), 0o600); err != nil {
		t.Fatal(err)
	}
	// Backdate transcript so state.Compute treats the Session as idle, not recently active.
	past := time.Now().Add(-5 * time.Minute)
	_ = os.Chtimes(transcript, past, past)

	logFile := filepath.Join(home, "invocations.log")
	binPath := filepath.Join(binDir, "claude")
	installFakeHarnessBinary(t, binPath)

	t.Setenv("PATH", binDir+":/bin:/usr/bin")
	t.Setenv("CLAUDE_CONFIG_DIR", storeRoot)
	t.Setenv("AX_FAKE_HARNESS_LOG", logFile)
	t.Setenv("AX_FAKE_CLAUDE_SESSIONS", filepath.Join(storeRoot, "sessions"))
	t.Setenv("AX_FAKE_SESSION_ID", id)
	cfgText := fmt.Sprintf(`offline = true
auto_stores = false
mux = "none"

[[harness]]
name = "claude"
format = "claude"
glob = [%q]
id_regex = "/(?P<id>[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12})\\.jsonl$"
launch_argv = [%q, "--session-id", "{newid}"]
resume_argv = [%q, "--resume", "{transcript}"]
skip_permissions = "--dangerously-skip-permissions"
guarded_permissions = "--permission-mode manual"
`, filepath.Join(storeRoot, "projects", "*", "*.jsonl"), binPath, binPath)
	if err := os.WriteFile(config.Path(), []byte(cfgText), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	h, ok := harness.LookupConfig(cfg.Harnesses, "claude")
	if !ok {
		t.Fatal("claude harness missing from fixture config")
	}

	launchArgv := append([]string{binPath, "--session-id", id}, extraArgs...)
	info, err := harness.StartDetached(t.Context(), h, id, dir, nativeCommand{
		SessionID: id,
		Argv:      launchArgv,
		Dir:       dir,
		Env: []string{
			"CLAUDE_CONFIG_DIR=" + storeRoot,
			"AX_FAKE_HARNESS_LOG=" + logFile,
			"AX_FAKE_CLAUDE_SESSIONS=" + filepath.Join(storeRoot, "sessions"),
			"AX_FAKE_SESSION_ID=" + id,
		},
	})
	if err != nil {
		t.Fatalf("StartDetached fixture: %v", err)
	}
	t.Cleanup(func() {
		for _, run := range broker.List() {
			if run.ID == id {
				_ = broker.Stop(context.Background(), run.ID, run.RunID)
			}
		}
	})

	// Wait until the fixture harness has registered its native session file and initialized PTYReady.
	deadline := time.Now().Add(5 * time.Second)
	for {
		cur, ok := broker.Lookup(id)
		if ok && cur.NativeVerified {
			if st, err := broker.Readiness(t.Context(), id, cur.RunID); err == nil && st.PTYReady() {
				info = cur
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("fixture did not become native-verified and PTY-ready (last info=%+v)", cur)
		}
		time.Sleep(40 * time.Millisecond)
	}

	return syntheticClaudeFixture{
		home: home, dir: dir, storeRoot: storeRoot, transcript: transcript,
		logFile: logFile, binPath: binPath, id: id, cfg: cfg, harness: h,
	}, info
}

func withSimulatedNewerInstall(t *testing.T, version string) func() {
	t.Helper()
	oldInstalled := supervisorInstalledMeta
	oldLookup := supervisorLookup
	oldCensus := supervisorCensus
	oldStart := supervisorStartDetached

	installedMeta := broker.SupervisorMeta{
		Protocol:     broker.SupervisorProtocol,
		Version:      version,
		Commit:       "222222222222",
		Distribution: "release",
		BinarySHA256: strings.Repeat("2", 64),
		Capabilities: []string{broker.CapGuardedStop},
	}
	oldMeta := broker.SupervisorMeta{
		Protocol:     broker.SupervisorProtocol,
		Version:      "v0.1.0",
		Commit:       "111111111111",
		Distribution: "release",
		BinarySHA256: strings.Repeat("1", 64),
		Capabilities: []string{broker.CapGuardedStop},
	}
	upgradedRuns := map[string]bool{}
	tagMeta := func(info broker.Info) broker.Info {
		if info.RunID == "" {
			return info
		}
		if upgradedRuns[info.RunID] {
			info.Supervisor = installedMeta.Clone()
		} else {
			info.Supervisor = oldMeta.Clone()
		}
		return info
	}

	supervisorInstalledMeta = func() broker.SupervisorMeta { return installedMeta }
	supervisorLookup = func(id string) (broker.Info, bool) {
		info, ok := oldLookup(id)
		if !ok {
			return info, false
		}
		return tagMeta(info), true
	}
	supervisorCensus = func() []broker.Info {
		runs := oldCensus()
		for i := range runs {
			runs[i] = tagMeta(runs[i])
		}
		return runs
	}
	supervisorStartDetached = func(ctx context.Context, h config.Harness, id, dir string, p harness.CommandPlan) (broker.Info, error) {
		info, err := oldStart(ctx, h, id, dir, p)
		if err == nil && info.RunID != "" {
			upgradedRuns[info.RunID] = true
			info.Supervisor = installedMeta.Clone()
		}
		return info, err
	}
	restore := func() {
		supervisorInstalledMeta = oldInstalled
		supervisorLookup = oldLookup
		supervisorCensus = oldCensus
		supervisorStartDetached = oldStart
	}
	t.Cleanup(restore)
	return restore
}

func TestSupervisorUpgradeResumeSelectors(t *testing.T) {
	if !broker.Available() {
		t.Skip("managed PTY unavailable")
	}
	dir := isolate(t)
	cfg := config.Default()
	id := uuid.NewString()
	file := filepath.Join(dir, "saved history", id+".jsonl")
	route := axdir.StatePath("omp-tui", "route.ts")
	t.Setenv("PATH", dir)
	for _, tc := range []struct {
		name    string
		running []string
		want    []string
		wrong   []string
	}{
		{"claude", []string{"--session-id", id}, []string{"--resume", file}, []string{"--continue"}},
		{"pi", []string{"--session-id", id}, []string{"--session", file}, []string{"--session-id", "{id}"}},
		{"omp", []string{"--resume", file, "--extension", route, "--approval-mode=yolo"}, []string{"--resume", file, "--approval-mode=yolo"}, []string{"--resume", "{id}"}},
		{"codex", nil, []string{"resume", id, "-c", "check_for_update_on_startup=false"}, []string{"resume", "--last"}},
		{"opencode", []string{"--standalone"}, []string{"--session", id, "--standalone"}, []string{"--continue", "{id}"}},
		{"grok", []string{"--session-id", id}, []string{"--resume", id}, []string{"--session-id", "{id}"}},
		{"agy", nil, []string{"--conversation", id}, []string{"--resume", "{id}"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, ok := harness.LookupConfig(cfg.Harnesses, tc.name)
			if !ok {
				t.Fatalf("missing built-in %s", tc.name)
			}
			if err := os.Symlink("/bin/sh", filepath.Join(dir, tc.name)); err != nil {
				t.Fatal(err)
			}
			var s session.Session
			s.ID, s.File, s.Dir, s.Harness, s.Format = id, file, dir, h.Name, h.Format
			s.Isolated = h.Format == "opencode"
			running := append([]string{tc.name}, tc.running...)
			_, got, _, err := buildUpgradeResumePlan(cfg, h, s, broker.Info{}, running)
			if err != nil || !slices.Equal(got[1:], tc.want) {
				t.Fatalf("canonical plan: got %q, want %q, err=%v", got, tc.want, err)
			}
			for _, bad := range [][]string{
				nil, tc.wrong, {h.ResumeArgv[1]}, {h.ResumeArgv[1], "other"},
				{h.ResumeArgv[1], h.ResumeArgv[2], h.ResumeArgv[1], h.ResumeArgv[2]},
				{h.ResumeArgv[1], h.ResumeArgv[2], "--continue"},
			} {
				broken := h
				broken.ResumeArgv = append([]string{tc.name}, bad...)
				if _, _, _, err := buildUpgradeResumePlan(cfg, broken, s, broker.Info{}, running); err == nil {
					t.Errorf("accepted ambiguous resume_argv %q", broken.ResumeArgv)
				}
			}
		})
	}
}

func TestSupervisorUpgradePendingIdentity(t *testing.T) {
	oldLookup := supervisorLookup
	t.Cleanup(func() { supervisorLookup = oldLookup })
	next := broker.Info{ID: "saved", LaunchID: "saved", PID: 23, SupervisorPID: 22, RunID: strings.Repeat("1", 32)}
	// Even a verified startup receipt cannot substitute for fresh evidence.
	next.NativeVerified = true
	fresh := next
	fresh.NativeVerified = false
	supervisorLookup = func(string) (broker.Info, bool) { return fresh, true }
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	if _, err := waitForUpgradeIdentity(ctx, next); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("pending launch ID must time out without success, got %v", err)
	}
	for _, change := range []func(*broker.Info){
		func(i *broker.Info) { i.ID = "other" },
		func(i *broker.Info) { i.LaunchID = "other" },
		func(i *broker.Info) { i.Switched = true },
		func(i *broker.Info) { i.RunID = strings.Repeat("2", 32) },
		func(i *broker.Info) { i.PID++ },
		func(i *broker.Info) { i.SupervisorPID++ },
	} {
		fresh = next
		change(&fresh)
		if _, err := waitForUpgradeIdentity(t.Context(), next); err == nil {
			t.Errorf("accepted changed replacement: %+v", fresh)
		}
	}
}

func TestSupervisorUpgradePreviewConfirmPreservesModesAndIdentity(t *testing.T) {
	if !broker.Available() {
		t.Skip("managed PTY unavailable")
	}
	fx, info := setupSyntheticClaude(t, "--dangerously-skip-permissions", "--model", "sonnet")
	withSimulatedNewerInstall(t, "v0.2.0")

	// 1. Read-only status reports outdated + preview_required + redacted preserved modes (never raw argv).
	report, err := InspectSupervisors(t.Context(), fx.cfg, fx.id)
	if err != nil {
		t.Fatalf("InspectSupervisors: %v", err)
	}
	if !report.Supported || len(report.Supervisors) != 1 {
		t.Fatalf("unexpected report: %+v", report)
	}
	entry := report.Supervisors[0]
	if entry.Evidence != broker.EvidenceAttested || entry.VersionStatus != broker.VersionOutdated || entry.Eligibility != "preview_required" {
		t.Fatalf("expected attested/outdated/preview_required, got %+v", entry)
	}
	statusJSON, _ := json.Marshal(report)
	if strings.Contains(string(statusJSON), "--dangerously-skip-permissions") || strings.Contains(string(statusJSON), fx.transcript) {
		t.Fatalf("status JSON must not expose raw argv or transcript paths: %s", statusJSON)
	}
	if !slices.Contains(entry.PreservedModes, "permission mode: yolo") || !slices.Contains(entry.PreservedModes, "model settings") {
		t.Fatalf("expected safe preserved mode summary, got %q", entry.PreservedModes)
	}

	// 2. Preview without --confirm stops nothing and emits a bound confirm token.
	preview, err := UpgradeSupervisor(t.Context(), fx.cfg, SupervisorUpgradeOptions{
		SessionID: fx.id,
		RunID:     info.RunID,
	})
	if err != nil || preview.Status != "preview" || !strings.HasPrefix(preview.ConfirmToken, "upg-") || preview.StoppedOld || preview.StartedNew {
		t.Fatalf("preview: res=%+v err=%v", preview, err)
	}
	if cur, ok := broker.Lookup(fx.id); !ok || cur.RunID != info.RunID {
		t.Fatalf("preview unexpectedly mutated run: %+v", cur)
	}

	// 2b. Later activity (advancing InputSeq even when draft is cleared) invalidates the preview token!
	if err := broker.Send(t.Context(), fx.id, info.RunID, "hello", true, false); err != nil {
		t.Fatal(err)
	}
	afterActivity, err := UpgradeSupervisor(t.Context(), fx.cfg, SupervisorUpgradeOptions{
		SessionID: fx.id,
		RunID:     info.RunID,
		Confirm:   preview.ConfirmToken,
	})
	if err == nil || afterActivity.Status != "refused" || afterActivity.StoppedOld || !strings.Contains(afterActivity.Reason, "does not match") {
		t.Fatalf("expected stale preview token after later input to be refused, got res=%+v err=%v", afterActivity, err)
	}
	// Re-preview after input captures new InputSeq and fresh token.
	preview, err = UpgradeSupervisor(t.Context(), fx.cfg, SupervisorUpgradeOptions{
		SessionID: fx.id,
		RunID:     info.RunID,
	})
	if err != nil || preview.Status != "preview" || preview.InputSeq == 0 {
		t.Fatalf("re-preview after input: res=%+v err=%v", preview, err)
	}

	// 3. Wrong --confirm token fails closed without stopping anything.
	badConfirm, err := UpgradeSupervisor(t.Context(), fx.cfg, SupervisorUpgradeOptions{
		SessionID: fx.id,
		RunID:     info.RunID,
		Confirm:   "upg-0000000000000000",
	})
	if err == nil || badConfirm.Status != "refused" || badConfirm.StoppedOld {
		t.Fatalf("wrong confirm must refuse without stopping: res=%+v err=%v", badConfirm, err)
	}
	if cur, ok := broker.Lookup(fx.id); !ok || cur.RunID != info.RunID {
		t.Fatalf("wrong confirm stopped run: %+v", cur)
	}

	// 4. Valid --confirm upgrades via cold resume onto installed supervisor.
	// Make the startup grace window deterministic even on a fast machine.
	lookup := supervisorLookup
	pending, witnessed := true, false
	supervisorLookup = func(id string) (broker.Info, bool) {
		cur, ok := lookup(id)
		if ok && cur.RunID != info.RunID {
			if pending {
				cur.NativeVerified = false
				pending = false
			}
			witnessed = cur.NativeVerified
		}
		return cur, ok
	}
	upgraded, err := UpgradeSupervisor(t.Context(), fx.cfg, SupervisorUpgradeOptions{
		SessionID: fx.id,
		RunID:     info.RunID,
		Confirm:   preview.ConfirmToken,
	})
	if err != nil || upgraded.Status != "upgraded" || !upgraded.StoppedOld || !upgraded.StartedNew || !upgraded.Verified {
		t.Fatalf("confirmed upgrade failed: res=%+v err=%v", upgraded, err)
	}
	if upgraded.NewRunID == "" || upgraded.NewRunID == info.RunID || upgraded.NewChildPID == info.PID {
		t.Fatalf("expected fresh run and child PID, got %+v", upgraded)
	}

	if cur, ok := broker.Lookup(fx.id); !witnessed || !ok || !cur.NativeVerified || cur.RunID != upgraded.NewRunID {
		t.Fatalf("upgrade did not wait for native identity: %+v", cur)
	}

	// Native identity can precede the harness's input readiness.
	deadline := time.Now().Add(4 * time.Second)
	var logText string
	for {
		b, _ := os.ReadFile(fx.logFile)
		logText = string(b)
		ready, readyErr := broker.Readiness(t.Context(), fx.id, upgraded.NewRunID)
		if strings.Contains(logText, "[--resume]") && readyErr == nil && ready.PTYReady() {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("resumed harness not ready: log=%q readiness=%+v err=%v", logText, ready, readyErr)
		}
		time.Sleep(40 * time.Millisecond)
	}
	for _, want := range []string{"[--resume]", "[" + fx.transcript + "]", "[--dangerously-skip-permissions]", "[--model]", "[sonnet]"} {
		if !strings.Contains(logText, want) {
			t.Fatalf("resumed invocation missing %q in %q", want, logText)
		}
	}

	// 5. Status now reports current and up_to_date; replaying old token fails as stale.
	after, err := InspectSupervisors(t.Context(), fx.cfg, fx.id)
	if err != nil || len(after.Supervisors) != 1 || after.Supervisors[0].VersionStatus != broker.VersionCurrent || after.Supervisors[0].Eligibility != "up_to_date" {
		t.Fatalf("post-upgrade status: %+v, err=%v", after, err)
	}
	replay, err := UpgradeSupervisor(t.Context(), fx.cfg, SupervisorUpgradeOptions{
		SessionID: fx.id,
		RunID:     info.RunID,
		Confirm:   preview.ConfirmToken,
	})
	if err == nil || replay.Status != "refused" || replay.StoppedOld || !strings.Contains(replay.Reason, "stale --run-id") {
		t.Fatalf("replayed token must fail as stale: res=%+v err=%v", replay, err)
	}
}

func TestSupervisorUpgradeRefusalsLeaveSessionUntouched(t *testing.T) {
	if !broker.Available() {
		t.Skip("managed PTY unavailable")
	}

	t.Run("current and ahead refused", func(t *testing.T) {
		fx, info := setupSyntheticClaude(t)
		// Default (same binary): current.
		res, err := UpgradeSupervisor(t.Context(), fx.cfg, SupervisorUpgradeOptions{SessionID: fx.id, RunID: info.RunID})
		if err == nil || res.Status != "refused" || res.VersionStatus != broker.VersionCurrent || res.StoppedOld {
			t.Fatalf("current refusal: res=%+v err=%v", res, err)
		}

		// Ahead: running v0.3.0 vs installed v0.1.0 -> refuse downgrade.
		oldInstalled := supervisorInstalledMeta
		oldLookup := supervisorLookup
		t.Cleanup(func() { supervisorInstalledMeta = oldInstalled; supervisorLookup = oldLookup })
		supervisorInstalledMeta = func() broker.SupervisorMeta {
			return broker.SupervisorMeta{Protocol: 1, Version: "v0.1.0", BinarySHA256: strings.Repeat("1", 64), Capabilities: []string{broker.CapGuardedStop}}
		}
		supervisorLookup = func(id string) (broker.Info, bool) {
			cur, ok := oldLookup(id)
			if ok {
				cur.Supervisor = &broker.SupervisorMeta{Protocol: 1, Version: "v0.3.0", BinarySHA256: strings.Repeat("3", 64), Capabilities: []string{broker.CapGuardedStop}}
			}
			return cur, ok
		}
		res, err = UpgradeSupervisor(t.Context(), fx.cfg, SupervisorUpgradeOptions{SessionID: fx.id, RunID: info.RunID})
		if err == nil || res.Status != "refused" || res.VersionStatus != broker.VersionAhead || !strings.Contains(res.Reason, "downgrade") {
			t.Fatalf("ahead refusal: res=%+v err=%v", res, err)
		}
	})

	t.Run("legacy supervisor refused with unknown evidence and recovery", func(t *testing.T) {
		fx, info := setupSyntheticClaude(t)
		oldLookup := supervisorLookup
		t.Cleanup(func() { supervisorLookup = oldLookup })
		supervisorLookup = func(id string) (broker.Info, bool) {
			cur, ok := oldLookup(id)
			if ok {
				cur.Supervisor = nil // legacy supervisor without metadata
			}
			return cur, ok
		}
		res, err := UpgradeSupervisor(t.Context(), fx.cfg, SupervisorUpgradeOptions{SessionID: fx.id, RunID: info.RunID})
		if err == nil || res.Status != "refused" || res.Evidence != broker.EvidenceUnknown || res.VersionStatus != broker.VersionUnknown {
			t.Fatalf("legacy refusal: res=%+v err=%v", res, err)
		}
		if !strings.Contains(res.Recovery, "ax attach "+fx.id) || !strings.Contains(res.Recovery, "Ctrl+]") {
			t.Fatalf("legacy recovery missing actionable instructions: %q", res.Recovery)
		}
		if cur, ok := broker.Lookup(fx.id); !ok || cur.RunID != info.RunID {
			t.Fatal("legacy supervisor must not be stopped")
		}
	})

	t.Run("active, waiting, draft, custom shell, self, stale, unmanaged, non-resumable, ambiguous", func(t *testing.T) {
		fx, info := setupSyntheticClaude(t)
		withSimulatedNewerInstall(t, "v0.2.0")

		// Stale run ID.
		staleRun := strings.Repeat("f", 32)
		if res, err := UpgradeSupervisor(t.Context(), fx.cfg, SupervisorUpgradeOptions{SessionID: fx.id, RunID: staleRun}); err == nil || !strings.Contains(res.Reason, "stale --run-id") {
			t.Fatalf("stale run refusal: res=%+v err=%v", res, err)
		}

		// Unmanaged / missing ID.
		missingID := uuid.NewString()
		if res, err := UpgradeSupervisor(t.Context(), fx.cfg, SupervisorUpgradeOptions{SessionID: missingID, RunID: staleRun}); err == nil || res.Status != "refused" {
			t.Fatalf("missing ID refusal: res=%+v err=%v", res, err)
		}

		// Active (working hookstate).
		if err := state.WriteHook(fx.id, state.Working); err != nil {
			t.Fatal(err)
		}
		if res, err := UpgradeSupervisor(t.Context(), fx.cfg, SupervisorUpgradeOptions{SessionID: fx.id, RunID: info.RunID}); err == nil || !strings.Contains(strings.Join(res.Blockers, ";"), "active/working") {
			t.Fatalf("active refusal: res=%+v err=%v", res, err)
		}

		// Waiting (blocked hookstate).
		if err := state.WriteHook(fx.id, "blocked"); err != nil {
			t.Fatal(err)
		}
		if res, err := UpgradeSupervisor(t.Context(), fx.cfg, SupervisorUpgradeOptions{SessionID: fx.id, RunID: info.RunID}); err == nil || !strings.Contains(strings.Join(res.Blockers, ";"), "waiting") {
			t.Fatalf("waiting refusal: res=%+v err=%v", res, err)
		}
		state.RemoveHook(fx.id)

		// Custom shell refusal.
		shellCfg := fx.cfg
		shellCfg.Shell = "sh -c"
		if res, err := UpgradeSupervisor(t.Context(), shellCfg, SupervisorUpgradeOptions{SessionID: fx.id, RunID: info.RunID}); err == nil || !strings.Contains(strings.Join(res.Blockers, ";"), "custom config shell") {
			t.Fatalf("custom shell refusal: res=%+v err=%v", res, err)
		}

		// Self-session refusal via ancestor PID, empty ancestry fail-closed, AX_MANAGED_RUN_ID, and AX_SESSION_ID.
		oldAncestors := supervisorCallerAncestors
		supervisorCallerAncestors = func() []int { return []int{os.Getpid(), info.PID} }
		if res, err := UpgradeSupervisor(t.Context(), fx.cfg, SupervisorUpgradeOptions{SessionID: fx.id, RunID: info.RunID}); err == nil || !strings.Contains(strings.Join(res.Blockers, ";"), "hosting this command") {
			t.Fatalf("self ancestor refusal: res=%+v err=%v", res, err)
		}
		supervisorCallerAncestors = func() []int { return nil }
		if res, err := UpgradeSupervisor(t.Context(), fx.cfg, SupervisorUpgradeOptions{SessionID: fx.id, RunID: info.RunID}); err == nil || !strings.Contains(strings.Join(res.Blockers, ";"), "process ancestry") {
			t.Fatalf("empty ancestry fail-closed refusal: res=%+v err=%v", res, err)
		}
		supervisorCallerAncestors = oldAncestors

		t.Setenv("AX_MANAGED_RUN_ID", info.RunID)
		if res, err := UpgradeSupervisor(t.Context(), fx.cfg, SupervisorUpgradeOptions{SessionID: fx.id, RunID: info.RunID}); err == nil || !strings.Contains(strings.Join(res.Blockers, ";"), "hosting this command") {
			t.Fatalf("self env refusal: res=%+v err=%v", res, err)
		}
		t.Setenv("AX_MANAGED_RUN_ID", "")

		t.Setenv("AX_SESSION_ID", fx.id)
		if res, err := UpgradeSupervisor(t.Context(), fx.cfg, SupervisorUpgradeOptions{SessionID: fx.id, RunID: info.RunID}); err == nil || !strings.Contains(strings.Join(res.Blockers, ";"), "hosting this command") {
			t.Fatalf("self AX_SESSION_ID refusal: res=%+v err=%v", res, err)
		}
		t.Setenv("AX_SESSION_ID", "")

		// Concurrent permission restart refusal.
		relPerm, err := live.ClaimPermissionRestart(fx.id)
		if err != nil {
			t.Fatal(err)
		}
		if res, err := UpgradeSupervisor(t.Context(), fx.cfg, SupervisorUpgradeOptions{SessionID: fx.id, RunID: info.RunID}); err == nil || !strings.Contains(strings.Join(res.Blockers, ";"), "permission restart") {
			t.Fatalf("concurrent perm restart refusal: res=%+v err=%v", res, err)
		}
		relPerm()

		// Ambiguous saved history (duplicate transcript in a second configured store).
		dupStore := filepath.Join(fx.home, ".claude-dup", "projects", "-project")
		if err := os.MkdirAll(dupStore, 0o700); err != nil {
			t.Fatal(err)
		}
		dupTranscript := filepath.Join(dupStore, fx.id+".jsonl")
		data, err := os.ReadFile(fx.transcript)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(dupTranscript, data, 0o600); err != nil {
			t.Fatal(err)
		}
		dupCfg := fx.cfg
		dupCfg.Harnesses = slices.Clone(fx.cfg.Harnesses)
		dupCfg.Harnesses[0].Stores = nil
		dupCfg.Harnesses[0].Glob = append(slices.Clone(dupCfg.Harnesses[0].Glob), filepath.Join(fx.home, ".claude-dup", "projects", "*", "*.jsonl"))
		config.ResolveStores(&dupCfg, nil)
		if res, err := UpgradeSupervisor(t.Context(), dupCfg, SupervisorUpgradeOptions{SessionID: fx.id, RunID: info.RunID}); err == nil || !strings.Contains(strings.Join(res.Blockers, ";"), "ambiguous") {
			t.Fatalf("ambiguous history refusal: res=%+v err=%v", res, err)
		}

		// Draft refusal in PTY.
		if err := broker.Send(t.Context(), fx.id, info.RunID, "unsent draft", false, false); err != nil {
			t.Fatal(err)
		}
		if res, err := UpgradeSupervisor(t.Context(), fx.cfg, SupervisorUpgradeOptions{SessionID: fx.id, RunID: info.RunID}); err == nil || !strings.Contains(strings.Join(res.Blockers, ";"), "draft") {
			t.Fatalf("draft refusal: res=%+v err=%v", res, err)
		}

		// Non-resumable (deleted transcript on disk).
		_ = os.Remove(fx.transcript)
		if res, err := UpgradeSupervisor(t.Context(), fx.cfg, SupervisorUpgradeOptions{SessionID: fx.id, RunID: info.RunID}); err == nil || !strings.Contains(strings.Join(res.Blockers, ";"), "no saved resumable history") {
			t.Fatalf("non-resumable refusal: res=%+v err=%v", res, err)
		}

		// Verify the original supervisor stayed running throughout every single refusal!
		if cur, ok := broker.Lookup(fx.id); !ok || cur.RunID != info.RunID || cur.PID != info.PID {
			t.Fatalf("refusal mutated live supervisor: %+v ok=%v", cur, ok)
		}
	})

	t.Run("Claude continue cannot redirect upgrade to newer history", func(t *testing.T) {
		fx, info := setupSyntheticClaude(t)
		withSimulatedNewerInstall(t, "v0.2.0")
		opts := SupervisorUpgradeOptions{SessionID: fx.id, RunID: info.RunID}
		preview, err := UpgradeSupervisor(t.Context(), fx.cfg, opts)
		if err != nil || preview.ConfirmToken == "" {
			t.Fatalf("preview: %+v %v", preview, err)
		}
		other := uuid.NewString()
		body := fmt.Sprintf("{\"type\":\"user\",\"sessionId\":%q,\"cwd\":%q,\"message\":{\"role\":\"user\",\"content\":\"newer\"}}\n", other, fx.dir)
		if err := os.WriteFile(filepath.Join(filepath.Dir(fx.transcript), other+".jsonl"), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		fx.cfg.Harnesses[0].ResumeArgv = []string{fx.binPath, "--continue"}
		for _, token := range []string{"", preview.ConfirmToken} {
			opts.Confirm = token
			res, err := UpgradeSupervisor(t.Context(), fx.cfg, opts)
			if err == nil || res.Status != "refused" || res.ConfirmToken != "" || res.StoppedOld || res.StartedNew || !strings.Contains(res.Reason, "selector") {
				t.Fatalf("unsafe selector: %+v %v", res, err)
			}
		}
		if cur, ok := broker.Lookup(fx.id); !ok || cur.RunID != info.RunID || cur.PID != info.PID {
			t.Fatalf("original run changed: %+v", cur)
		}
	})

	t.Run("unpreservable launch options refused", func(t *testing.T) {
		fx, info := setupSyntheticClaude(t, "--deny", "Edit")
		withSimulatedNewerInstall(t, "v0.2.0")
		res, err := UpgradeSupervisor(t.Context(), fx.cfg, SupervisorUpgradeOptions{SessionID: fx.id, RunID: info.RunID})
		if err == nil || res.Status != "refused" || !strings.Contains(strings.Join(res.Blockers, ";"), "cannot preserve") {
			t.Fatalf("unpreservable args refusal: res=%+v err=%v", res, err)
		}
	})

	t.Run("invalid session IDs rejected with ErrInvalidInput", func(t *testing.T) {
		for _, badID := range []string{"", "host/abc", "pane-1", "proc-2", " bad "} {
			if _, err := UpgradeSupervisor(t.Context(), config.Config{}, SupervisorUpgradeOptions{SessionID: badID, RunID: strings.Repeat("a", 32)}); !errors.Is(err, service.ErrInvalidInput) {
				t.Fatalf("id %q err=%v, want ErrInvalidInput", badID, err)
			}
		}
	})

	t.Run("dynamic in-place Codex permission divergence refused", func(t *testing.T) {
		home := isolate(t)
		dir := filepath.Join(home, "codex-proj")
		binDir := filepath.Join(home, "bin")
		for _, d := range []string{dir, binDir} {
			if err := os.MkdirAll(d, 0o700); err != nil {
				t.Fatal(err)
			}
		}
		codexBin := filepath.Join(binDir, "codex")
		installFakeHarnessBinary(t, codexBin)
		t.Setenv("PATH", binDir+":/bin:/usr/bin")

		id := uuid.NewString()
		h := config.Harness{
			Name:               "codex",
			Format:             "codex",
			LaunchArgv:         []string{codexBin},
			ResumeArgv:         []string{codexBin, "resume", "{id}"},
			SkipPermissions:    "--dangerously-bypass-approvals-and-sandbox",
			GuardedPermissions: "--sandbox workspace-write --ask-for-approval on-request",
		}
		cfg := config.Config{Harnesses: []config.Harness{h}}
		started := time.Now().Add(-time.Minute)
		// Started guarded, then toggled to bypass in-place after launch.
		s := session.Session{
			Details:  session.Details{ID: id, Harness: "codex", Dir: dir},
			Format:   "codex",
			Bypass:   true,
			BypassAt: started.Add(10 * time.Second),
		}
		info := broker.Info{ID: id, RunID: strings.Repeat("a", 32), Harness: "codex", Format: "codex", Dir: dir, PID: os.Getpid(), Started: started}
		guardedArgv := []string{codexBin, "--sandbox", "workspace-write", "--ask-for-approval", "on-request"}
		if _, _, _, err := buildUpgradeResumePlan(cfg, h, s, info, guardedArgv); err == nil || !strings.Contains(err.Error(), "changed in-place") {
			t.Fatalf("expected dynamic permission divergence refusal, got err=%v", err)
		}
		// Matching YOLO argv + Bypass=true succeeds.
		yoloArgv := []string{codexBin, "--dangerously-bypass-approvals-and-sandbox"}
		if _, cleanArgv, modes, err := buildUpgradeResumePlan(cfg, h, s, info, yoloArgv); err != nil || !slices.Contains(cleanArgv, "--dangerously-bypass-approvals-and-sandbox") || !slices.Contains(modes, "permission mode: yolo") {
			t.Fatalf("expected matching YOLO mode preservation, got argv=%q modes=%q err=%v", cleanArgv, modes, err)
		}
	})
}

func TestSupervisorUpgradeFailureContainment(t *testing.T) {
	if !broker.Available() {
		t.Skip("managed PTY unavailable")
	}

	t.Run("uncertain stop never launches replacement", func(t *testing.T) {
		fx, info := setupSyntheticClaude(t)
		withSimulatedNewerInstall(t, "v0.2.0")
		preview, err := UpgradeSupervisor(t.Context(), fx.cfg, SupervisorUpgradeOptions{SessionID: fx.id, RunID: info.RunID})
		if err != nil || preview.ConfirmToken == "" {
			t.Fatalf("preview: %+v %v", preview, err)
		}
		oldStop := supervisorStopForUpgrade
		oldStart := supervisorStartDetached
		t.Cleanup(func() { supervisorStopForUpgrade = oldStop; supervisorStartDetached = oldStart })
		launched := false
		supervisorStopForUpgrade = func(context.Context, broker.Info, uint64) error { return broker.ErrStopUnknown }
		supervisorStartDetached = func(context.Context, config.Harness, string, string, harness.CommandPlan) (broker.Info, error) {
			launched = true
			return broker.Info{}, nil
		}
		res, err := UpgradeSupervisor(t.Context(), fx.cfg, SupervisorUpgradeOptions{
			SessionID: fx.id, RunID: info.RunID, Confirm: preview.ConfirmToken,
		})
		if err == nil || res.Status != "uncertain" || !res.StopUncertain || res.StoppedOld || res.StartedNew || launched {
			t.Fatalf("uncertain stop containment failed: res=%+v err=%v launched=%v", res, err, launched)
		}
	})

	t.Run("replacement switches before verification", func(t *testing.T) {
		fx, info := setupSyntheticClaude(t)
		withSimulatedNewerInstall(t, "v0.2.0")
		opts := SupervisorUpgradeOptions{SessionID: fx.id, RunID: info.RunID}
		preview, err := UpgradeSupervisor(t.Context(), fx.cfg, opts)
		if err != nil || preview.ConfirmToken == "" {
			t.Fatalf("preview: %+v %v", preview, err)
		}
		lookup := supervisorLookup
		supervisorLookup = func(id string) (broker.Info, bool) {
			cur, ok := lookup(id)
			if ok && cur.RunID != info.RunID {
				cur.Switched = true
			}
			return cur, ok
		}
		opts.Confirm = preview.ConfirmToken
		res, err := UpgradeSupervisor(t.Context(), fx.cfg, opts)
		if err == nil || res.Status != "failed" || res.Verified || !res.StoppedOld || !res.StartedNew || !strings.Contains(res.Recovery, "Do NOT start a second copy") {
			t.Fatalf("unverified replacement: %+v %v", res, err)
		}
		if cur, ok := broker.Lookup(fx.id); !ok || cur.RunID != res.NewRunID {
			t.Fatalf("replacement not left for inspection: %+v", cur)
		}
	})

	t.Run("post-stop replacement failure reports stopped_old=true and recovery", func(t *testing.T) {
		fx, info := setupSyntheticClaude(t)
		withSimulatedNewerInstall(t, "v0.2.0")
		preview, err := UpgradeSupervisor(t.Context(), fx.cfg, SupervisorUpgradeOptions{SessionID: fx.id, RunID: info.RunID})
		if err != nil || preview.ConfirmToken == "" {
			t.Fatalf("preview: %+v %v", preview, err)
		}
		oldStart := supervisorStartDetached
		t.Cleanup(func() { supervisorStartDetached = oldStart })
		supervisorStartDetached = func(context.Context, config.Harness, string, string, harness.CommandPlan) (broker.Info, error) {
			return broker.Info{}, errors.New("synthetic launch error")
		}
		res, err := UpgradeSupervisor(t.Context(), fx.cfg, SupervisorUpgradeOptions{
			SessionID: fx.id, RunID: info.RunID, Confirm: preview.ConfirmToken,
		})
		if err == nil || res.Status != "failed" || !res.StoppedOld || res.StartedNew || !strings.Contains(res.Recovery, "ax attach "+fx.id) {
			t.Fatalf("post-stop failure containment: res=%+v err=%v", res, err)
		}
	})

	testOMP := func(t *testing.T, legacy bool) {
		home := isolate(t)
		dir := filepath.Join(home, "omp-proj")
		store := filepath.Join(home, ".omp", "agent", "sessions", "-omp-proj")
		binDir := filepath.Join(home, "bin")
		for _, d := range []string{dir, store, binDir} {
			if err := os.MkdirAll(d, 0o700); err != nil {
				t.Fatal(err)
			}
		}
		id := uuid.NewString()
		transcript := filepath.Join(store, id+".jsonl")
		ompHeader := fmt.Sprintf("{\"type\":\"title\",\"v\":1,\"title\":\"OMP test\",\"pad\":\"   \"}\n{\"type\":\"session\",\"version\":3,\"id\":%q,\"cwd\":%q}\n", id, dir)
		if err := os.WriteFile(transcript, []byte(ompHeader), 0o600); err != nil {
			t.Fatal(err)
		}
		past := time.Now().Add(-5 * time.Minute)
		_ = os.Chtimes(transcript, past, past)

		// Compiled fake omp executable that answers `session` lease checks and stays ready in raw+bp PTY.
		ompBin := filepath.Join(binDir, "omp")
		installFakeHarnessBinary(t, ompBin)
		leaseFile := filepath.Join(home, "omp.lease")
		t.Setenv("PATH", binDir+":/bin:/usr/bin")
		t.Setenv("PI_CODING_AGENT_DIR", filepath.Join(home, ".omp", "agent"))
		t.Setenv("AX_FAKE_SESSION_ID", id)
		t.Setenv("AX_FAKE_OMP_LEASE_FILE", leaseFile)
		t.Setenv("AX_FAKE_CLAUDE_SESSIONS", "")
		t.Setenv("AX_FAKE_HARNESS_LOG", "")
		cfgText := fmt.Sprintf(`offline = true
auto_stores = false
mux = "none"

[[harness]]
name = "omp"
format = "omp"
glob = [%q]
launch_argv = [%q, "--session-id", "{newid}"]
resume_argv = [%q, "--resume", "{transcript}"]
skip_permissions = "--approval-mode=yolo"
guarded_permissions = "--approval-mode=always-ask"
`, filepath.Join(home, ".omp", "agent", "sessions", "*", "*.jsonl"), ompBin, ompBin)
		if err := os.WriteFile(config.Path(), []byte(cfgText), 0o600); err != nil {
			t.Fatal(err)
		}
		cfg, err := config.Load()
		if err != nil {
			t.Fatal(err)
		}
		h, _ := harness.LookupConfig(cfg.Harnesses, "omp")
		info, err := harness.StartDetached(t.Context(), h, id, dir, nativeCommand{
			SessionID: id,
			Argv:      []string{ompBin, "--session-id", id, "--approval-mode=always-ask", "--system-prompt", "TOP-SECRET-SYSTEM-PROMPT"},
			Dir:       dir,
		})
		if err != nil {
			t.Fatalf("StartDetached omp: %v", err)
		}
		t.Cleanup(func() {
			for _, run := range broker.List() {
				if run.ID == id {
					_ = broker.Stop(context.Background(), run.ID, run.RunID)
				}
			}
		})

		// Wait for the fixture's route and PTY.
		routeFile := filepath.Join(axdir.State("omp-tui"), strconv.Itoa(info.PID))
		deadline := time.Now().Add(5 * time.Second)
		for {
			cur, ok := broker.Lookup(id)
			if ok && cur.NativeVerified {
				if st, err := broker.Readiness(t.Context(), id, cur.RunID); err == nil && st.PTYReady() {
					info = cur
					break
				}
			}
			if time.Now().After(deadline) {
				t.Fatalf("omp fixture not ready: %+v", cur)
			}
			time.Sleep(40 * time.Millisecond)
		}

		// 1. Read-only `status` must NEVER write .check and must redact system prompt values.
		withSimulatedNewerInstall(t, "v0.2.0")
		statusRep, err := InspectSupervisors(t.Context(), cfg, id)
		if err != nil || len(statusRep.Supervisors) != 1 {
			t.Fatalf("omp status: %+v err=%v", statusRep, err)
		}
		if _, statErr := os.Stat(routeFile + ".check"); !os.IsNotExist(statErr) {
			t.Fatalf("read-only status wrote OMP .check file: %v", statErr)
		}
		statusBytes, _ := json.Marshal(statusRep)
		if strings.Contains(string(statusBytes), "TOP-SECRET-SYSTEM-PROMPT") {
			t.Fatalf("status leaked sensitive system prompt: %s", statusBytes)
		}
		if statusRep.Supervisors[0].Eligibility != "preview_required" || !slices.Contains(statusRep.Supervisors[0].PreservedModes, "system prompt (redacted)") || !slices.Contains(statusRep.Supervisors[0].PreservedModes, "approval mode: always-ask") {
			t.Fatalf("unexpected OMP status entry: %+v", statusRep.Supervisors[0])
		}

		// 2. Simulate OMP route heartbeat replying Idle=false (unsaved editor draft) -> preview refused!
		var editorIdle atomic.Bool
		stopResponder := make(chan struct{})
		responderDone := make(chan struct{})
		defer func() {
			close(stopResponder)
			<-responderDone
		}()
		go func() {
			defer close(responderDone)
			checkPath := routeFile + ".check"
			checkedPath := routeFile + ".checked"
			for {
				select {
				case <-stopResponder:
					return
				case <-time.After(15 * time.Millisecond):
					nonce, err := os.ReadFile(checkPath)
					if err != nil || len(nonce) == 0 {
						continue
					}
					body, _ := json.Marshal(map[string]any{
						"Nonce": strings.TrimSpace(string(nonce)),
						"ID":    id,
						"File":  transcript,
						"Idle":  editorIdle.Load(),
					})
					_ = axdir.WriteFileAtomic(checkedPath, body, 0o600)
				}
			}
		}()

		res, err := UpgradeSupervisor(t.Context(), cfg, SupervisorUpgradeOptions{SessionID: id, RunID: info.RunID})
		if err == nil || res.Status != "refused" || !strings.Contains(strings.Join(res.Blockers, ";"), "unsaved input") {
			t.Fatalf("expected OMP editor draft refusal, got res=%+v err=%v", res, err)
		}

		editorIdle.Store(true)
		if !legacy {
			opts := SupervisorUpgradeOptions{SessionID: id, RunID: info.RunID}
			preview, err := UpgradeSupervisor(t.Context(), cfg, opts)
			if err != nil || preview.LegacyOMPGuarded || preview.ConfirmToken == "" {
				t.Fatalf("OMP preview: %+v %v", preview, err)
			}
			opts.Confirm = preview.ConfirmToken
			res, err := UpgradeSupervisor(t.Context(), cfg, opts)
			cur, ok := broker.Lookup(id)
			if err != nil || !res.Verified || res.Status != "upgraded" || !ok || !cur.NativeVerified ||
				cur.RunID != res.NewRunID || cur.RunID == info.RunID || cur.LaunchID != id {
				t.Fatalf("OMP guarded upgrade: %+v current=%+v err=%v", res, cur, err)
			}
			return
		}

		// Simulate legacy OMP (unknown version) with the guarded stop_omp_ready path.
		oldLookup := supervisorLookup
		oldStart := supervisorStartDetached
		var usedLegacyStop bool
		oldLegacyStop := supervisorStopLegacyOMP
		upgradedRuns := map[string]bool{}
		installedNow := supervisorInstalledMeta()
		supervisorLookup = func(lookupID string) (broker.Info, bool) {
			cur, ok := broker.Lookup(lookupID)
			if !ok {
				return cur, false
			}
			if upgradedRuns[cur.RunID] {
				cur.Supervisor = installedNow.Clone()
			} else {
				cur.Supervisor = nil
				cur.NativeVerified = false
			}
			return cur, true
		}
		supervisorStopLegacyOMP = func(ctx context.Context, run broker.Info, seq uint64) error {
			usedLegacyStop = true
			return broker.StopLegacyOMPForUpgrade(ctx, run, seq)
		}
		supervisorStartDetached = func(ctx context.Context, h config.Harness, sid, dir string, p harness.CommandPlan) (broker.Info, error) {
			next, err := harness.StartDetached(ctx, h, sid, dir, p)
			if err == nil && next.RunID != "" {
				upgradedRuns[next.RunID] = true
				next.Supervisor = installedNow.Clone()
			}
			return next, err
		}
		t.Cleanup(func() {
			supervisorLookup = oldLookup
			supervisorStopLegacyOMP = oldLegacyStop
			supervisorStartDetached = oldStart
		})

		legPreview, err := UpgradeSupervisor(t.Context(), cfg, SupervisorUpgradeOptions{SessionID: id, RunID: info.RunID})
		if err != nil || legPreview.Status != "preview" || !legPreview.LegacyOMPGuarded || legPreview.Evidence != broker.EvidenceUnknown || legPreview.VersionStatus != broker.VersionUnknown {
			t.Fatalf("legacy OMP preview failed: res=%+v err=%v", legPreview, err)
		}
		legPreviewJSON, _ := json.Marshal(legPreview)
		if strings.Contains(string(legPreviewJSON), "TOP-SECRET-SYSTEM-PROMPT") {
			t.Fatalf("preview leaked sensitive system prompt: %s", legPreviewJSON)
		}
		legUp, err := UpgradeSupervisor(t.Context(), cfg, SupervisorUpgradeOptions{SessionID: id, RunID: info.RunID, Confirm: legPreview.ConfirmToken})
		if err != nil || legUp.Status != "upgraded" || !legUp.Verified || !usedLegacyStop {
			t.Fatalf("legacy OMP confirmed upgrade failed: res=%+v err=%v usedLegacyStop=%v", legUp, err, usedLegacyStop)
		}
	}
	t.Run("OMP editor draft and guarded upgrade", func(t *testing.T) { testOMP(t, false) })
	t.Run("legacy OMP editor draft and guarded upgrade", func(t *testing.T) { testOMP(t, true) })
}
