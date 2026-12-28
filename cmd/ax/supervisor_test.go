package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/app"
	"github.com/agentswitch-org/ax/internal/broker"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/service"
	"github.com/agentswitch-org/ax/internal/testcmd"
	"github.com/google/uuid"
)

func TestSupervisorCommandDispatchAndUsage(t *testing.T) {
	if !isKnownVerb("supervisor") {
		t.Fatal("isKnownVerb(supervisor) = false, want true")
	}
	if got := nearVerb("supervisr"); got != "supervisor" {
		t.Fatalf("nearVerb(supervisr) = %q, want supervisor", got)
	}
	action, name, args := classifyCmd([]string{"supervisor", "status", "--json"}, cfgWithDefault("claude"))
	if action != actionVerb || name != "supervisor" || !slices.Equal(args, []string{"status", "--json"}) {
		t.Fatalf("classify supervisor = %v/%q/%v", action, name, args)
	}
	usageOut := captureUsage(t)
	for _, want := range []string{"  ax supervisor status ", "  ax supervisor upgrade ", "ax supervisor status [--json]"} {
		if !strings.Contains(usageOut, want) {
			t.Fatalf("usage missing %q", want)
		}
	}
}

func TestSupervisorCLIArgumentValidation(t *testing.T) {
	cfg := config.Config{Mux: "none"}
	var out, errBuf bytes.Buffer

	if code := runSupervisorCommand(cfg, []string{"--help"}, &out, &errBuf); code != 0 || !strings.Contains(out.String(), "ax supervisor status") || !strings.Contains(out.String(), "ax supervisor upgrade") {
		t.Fatalf("help: code=%d out=%q err=%q", code, out.String(), errBuf.String())
	}

	badCases := []struct {
		name string
		args []string
	}{
		{"unknown subcommand", []string{"restart"}},
		{"status unknown flag", []string{"status", "--bogus"}},
		{"status host flag", []string{"status", "--host", "devbox"}},
		{"status extra arg", []string{"status", "a", "b"}},
		{"status remote host/id", []string{"status", "devbox/11111111-1111-4111-8111-111111111111"}},
		{"upgrade missing run-id", []string{"upgrade", "11111111-1111-4111-8111-111111111111"}},
		{"upgrade missing id", []string{"upgrade", "--run-id", strings.Repeat("a", 32)}},
		{"upgrade bad run-id", []string{"upgrade", "11111111-1111-4111-8111-111111111111", "--run-id", "not-hex"}},
		{"upgrade host flag", []string{"upgrade", "--host", "devbox", "11111111-1111-4111-8111-111111111111", "--run-id", strings.Repeat("a", 32)}},
		{"upgrade remote key", []string{"upgrade", "devbox/11111111-1111-4111-8111-111111111111", "--run-id", strings.Repeat("a", 32)}},
		{"upgrade pane handle", []string{"upgrade", "pane-1", "--run-id", strings.Repeat("a", 32)}},
		{"upgrade dry-run with confirm", []string{"upgrade", "11111111-1111-4111-8111-111111111111", "--run-id", strings.Repeat("a", 32), "--dry-run", "--confirm", "upg-1234567890abcdef"}},
		{"upgrade empty confirm", []string{"upgrade", "11111111-1111-4111-8111-111111111111", "--run-id", strings.Repeat("a", 32), "--confirm", ""}},
	}
	for _, tc := range badCases {
		t.Run(tc.name, func(t *testing.T) {
			out.Reset()
			errBuf.Reset()
			if code := runSupervisorCommand(cfg, tc.args, &out, &errBuf); code != 2 {
				t.Fatalf("%s: got exit %d, want 2 (out=%q err=%q)", tc.name, code, out.String(), errBuf.String())
			}
		})
	}
}

func TestSupervisorUpgradeRealTwoBinaries(t *testing.T) {
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		t.Skip("managed supervisors require macOS or Linux")
	}
	if !broker.Available() {
		t.Skip("broker unavailable")
	}

	tmp := t.TempDir()
	oldBin := filepath.Join(tmp, "ax-old")
	newBin := filepath.Join(tmp, "ax-new")

	buildBin := func(outPath, version, commit string) {
		t.Helper()
		ldflags := fmt.Sprintf("-X github.com/agentswitch-org/ax/internal/build.Distribution=release -X github.com/agentswitch-org/ax/internal/build.Version=%s -X github.com/agentswitch-org/ax/internal/build.Commit=%s", version, commit)
		// These two synthetic releases must not inherit the checkout's dirty flag.
		cmd := exec.Command("go", "build", "-buildvcs=false", "-ldflags", ldflags, "-o", outPath, ".")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("build %s: %v\n%s", outPath, err, out)
		}
	}
	buildBin(oldBin, "0.1.0", "111111111111")
	buildBin(newBin, "0.2.0", "222222222222")

	home := filepath.Join(tmp, "home")
	stateHome := filepath.Join(tmp, "state")
	configHome := filepath.Join(tmp, "config")
	projectDir := filepath.Join(home, "project")
	claudeRoot := filepath.Join(home, ".claude")
	projStore := filepath.Join(claudeRoot, "projects", "-project")
	sessStore := filepath.Join(claudeRoot, "sessions")
	binDir := filepath.Join(home, "bin")
	for _, d := range []string{home, stateHome, configHome, projectDir, projStore, sessStore, binDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}

	id := uuid.NewString()
	transcript := filepath.Join(projStore, id+".jsonl")
	transcriptBody := fmt.Sprintf("{\"type\":\"user\",\"sessionId\":%q,\"cwd\":%q,\"timestamp\":\"2026-01-01T00:00:00Z\",\"message\":{\"role\":\"user\",\"content\":\"preserve history\"}}\n", id, projectDir)
	if err := os.WriteFile(transcript, []byte(transcriptBody), 0o600); err != nil {
		t.Fatal(err)
	}
	past := time.Now().Add(-5 * time.Minute)
	_ = os.Chtimes(transcript, past, past)

	logFile := filepath.Join(home, "claude-invocations.log")
	claudeBin := filepath.Join(binDir, "claude")
	if out, err := exec.Command("go", "build", "-o", claudeBin, "./testdata/claude").CombinedOutput(); err != nil {
		t.Fatalf("build fake claude: %v\n%s", err, out)
	}

	cfgPath := filepath.Join(configHome, "ax", "config.toml")
	if err := os.MkdirAll(filepath.Dir(cfgPath), 0o700); err != nil {
		t.Fatal(err)
	}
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
`, filepath.Join(claudeRoot, "projects", "*", "*.jsonl"), claudeBin, claudeBin)
	if err := os.WriteFile(cfgPath, []byte(cfgText), 0o600); err != nil {
		t.Fatal(err)
	}

	// Pin both generations before the first attach, including failed starts
	// where no usable status or upgrade receipt is returned to the test.
	env := []string{
		testcmd.OwnSupervisors(t),
		"HOME=" + home,
		"XDG_STATE_HOME=" + stateHome,
		"XDG_CONFIG_HOME=" + configHome,
		"AX_CONFIG=" + cfgPath,
		"AX_OFFLINE=1",
		"CLAUDE_CONFIG_DIR=" + claudeRoot,
		"AX_FAKE_HARNESS_LOG=" + logFile,
		"AX_FAKE_CLAUDE_SESSIONS=" + sessStore,
		"AX_FAKE_SESSION_ID=" + id,
		"PATH=" + binDir + ":/bin:/usr/bin",
		"TERM=xterm-256color",
	}

	runAX := func(bin string, args ...string) (string, string, int) {
		t.Helper()
		cmd := exec.Command(bin, args...)
		cmd.Env = env
		cmd.Dir = projectDir
		var out, errB bytes.Buffer
		cmd.Stdout, cmd.Stderr = &out, &errB
		err := cmd.Run()
		code := 0
		if err != nil {
			exitErr, ok := err.(*exec.ExitError)
			if !ok {
				t.Fatalf("exec %s %v: %v", bin, args, err)
			}
			code = exitErr.ExitCode()
		}
		return out.String(), errB.String(), code
	}

	// Start the Session detached under ax-old with --yolo and --model sonnet.
	if out, errB, code := runAX(oldBin, "attach", "--detach", id, "--yolo", "--args", "--model sonnet"); code != 0 {
		t.Fatalf("oldBin attach --detach failed (%d): out=%q err=%q", code, out, errB)
	}

	// Wait until ax-new supervisor status sees the v0.1.0 supervisor eligible for preview.
	var status app.SupervisorStatusReport
	deadline := time.Now().Add(6 * time.Second)
	for {
		out, errB, code := runAX(newBin, "supervisor", "status", id, "--json")
		if code == 0 && json.Unmarshal([]byte(out), &status) == nil && len(status.Supervisors) == 1 && status.Supervisors[0].Eligibility == "preview_required" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("status never became preview_required (code=%d out=%q err=%q)", code, out, errB)
		}
		time.Sleep(60 * time.Millisecond)
	}

	s := status.Supervisors[0]
	if s.Evidence != broker.EvidenceAttested || s.VersionStatus != broker.VersionOutdated || s.Supervisor == nil || s.Supervisor.Version != "v0.1.0" || status.Installed.Version != "v0.2.0" {
		t.Fatalf("unexpected initial status: %+v", status)
	}

	// Human-readable status output reports installed vs running build, redacted preserved modes, and next step.
	humanStatus, humanErr, humanCode := runAX(newBin, "supervisor", "status", id)
	if humanCode != 0 || !strings.Contains(humanStatus, "v0.1.0") || !strings.Contains(humanStatus, "v0.2.0") || !strings.Contains(humanStatus, "preview_required") || !strings.Contains(humanStatus, "permission mode: yolo") || strings.Contains(humanStatus, "--dangerously-skip-permissions") {
		t.Fatalf("human status (%d): out=%q err=%q", humanCode, humanStatus, humanErr)
	}

	// Preview via ax-new (must not stop the v0.1.0 supervisor, and must not expose raw argv).
	prevHuman, prevHumanErr, prevHumanCode := runAX(newBin, "supervisor", "upgrade", id, "--run-id", s.RunID)
	if prevHumanCode != 0 || !strings.Contains(prevHuman, "preview only; nothing stopped") || !strings.Contains(prevHuman, "--confirm upg-") || strings.Contains(prevHuman, "--dangerously-skip-permissions") {
		t.Fatalf("human preview (%d): out=%q err=%q", prevHumanCode, prevHuman, prevHumanErr)
	}
	prevOut, prevErr, prevCode := runAX(newBin, "supervisor", "upgrade", id, "--run-id", s.RunID, "--json")
	if prevCode != 0 {
		t.Fatalf("preview failed (%d): out=%q err=%q", prevCode, prevOut, prevErr)
	}
	var preview app.SupervisorUpgradeResult
	if err := json.Unmarshal([]byte(prevOut), &preview); err != nil || preview.Status != "preview" || preview.ConfirmToken == "" || preview.StoppedOld {
		t.Fatalf("unexpected preview: %+v err=%v", preview, err)
	}

	// Confirm upgrade via ax-new -> cold resumes onto real v0.2.0 supervisor!
	upOut, upErr, upCode := runAX(newBin, "supervisor", "upgrade", id, "--run-id", s.RunID, "--confirm", preview.ConfirmToken, "--json")
	if upCode != 0 {
		t.Fatalf("confirmed upgrade failed (%d): out=%q err=%q", upCode, upOut, upErr)
	}
	var upgraded app.SupervisorUpgradeResult
	if err := json.Unmarshal([]byte(upOut), &upgraded); err != nil {
		t.Fatalf("decode upgrade result: %v (%q)", err, upOut)
	}
	if upgraded.Status != "upgraded" || !upgraded.StoppedOld || !upgraded.StartedNew || !upgraded.Verified ||
		upgraded.NewRunID == "" || upgraded.NewRunID == s.RunID || upgraded.NewSupervisorPID == s.SupervisorPID ||
		upgraded.From == nil || upgraded.From.Version != "v0.1.0" || upgraded.To.Version != "v0.2.0" {
		t.Fatalf("unexpected upgraded result: %+v", upgraded)
	}

	// Confirm status now reports current on v0.2.0 and inspect surfaces supervisor metadata.
	afterOut, afterErr, afterCode := runAX(newBin, "supervisor", "status", id, "--json")
	if afterCode != 0 {
		t.Fatalf("post-upgrade status failed (%d): out=%q err=%q", afterCode, afterOut, afterErr)
	}
	var after app.SupervisorStatusReport
	if err := json.Unmarshal([]byte(afterOut), &after); err != nil || len(after.Supervisors) != 1 ||
		after.Supervisors[0].VersionStatus != broker.VersionCurrent || after.Supervisors[0].Supervisor == nil ||
		after.Supervisors[0].Supervisor.Version != "v0.2.0" || after.Supervisors[0].Supervisor.Commit != "222222222222" {
		t.Fatalf("unexpected post-upgrade status: %+v err=%v", after, err)
	}

	inspOut, inspErr, inspCode := runAX(newBin, "inspect", id, "--json")
	if inspCode != 0 {
		t.Fatalf("inspect failed (%d): out=%q err=%q", inspCode, inspOut, inspErr)
	}
	var insp service.SessionInspection
	if err := json.Unmarshal([]byte(inspOut), &insp); err != nil || !insp.Managed || insp.RunID != upgraded.NewRunID || insp.Supervisor == nil || insp.Supervisor.Version != "v0.2.0" {
		t.Fatalf("unexpected inspect output: %+v err=%v", insp, err)
	}

	// Confirm preserved args and modes on the second invocation in claude-invocations.log.
	deadline = time.Now().Add(4 * time.Second)
	for {
		b, _ := os.ReadFile(logFile)
		lines := strings.Split(strings.TrimSpace(string(b)), "\n")
		if len(lines) >= 2 {
			second := lines[len(lines)-1]
			for _, want := range []string{"[--resume]", "[" + transcript + "]", "[--dangerously-skip-permissions]", "[--model]", "[sonnet]"} {
				if !strings.Contains(second, want) {
					t.Fatalf("second invocation missing %q: %q", want, second)
				}
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("expected 2 invocations, got %q", string(b))
		}
		time.Sleep(40 * time.Millisecond)
	}
}
