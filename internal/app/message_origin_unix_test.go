//go:build darwin || linux

package app

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/broker"
	"github.com/agentswitch-org/ax/internal/caller"
	"github.com/agentswitch-org/ax/internal/messageorigin"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/google/uuid"
)

func TestCLISendOriginHelper(t *testing.T) {
	target := os.Getenv("AX_TEST_ORIGIN_TARGET")
	if target == "" {
		return
	}
	mode := os.Getenv("AX_TEST_ORIGIN_MODE")
	text := os.Getenv("AX_TEST_ORIGIN_TEXT")
	a := App{mux: mux.New("none")}
	switch mode {
	case "send":
		a.Send([]string{target, text})
	case "no-enter":
		a.Send([]string{"--no-enter", target, text})
	case "interrupt":
		a.Send([]string{"--interrupt", target})
	default:
		t.Fatalf("unknown helper mode %q", mode)
	}
}

func TestAppSendVerifiedManagedAgentAndAntiSpoofing(t *testing.T) {
	home := isolate(t)
	writeAppCfg(t, "offline=true\nauto_stores=false\nmux='none'\n")

	targetID := uuid.NewString()
	senderID := uuid.NewString()
	targetInput := filepath.Join(home, "target.input")

	// Start target managed session that logs received lines to target.input.
	targetScript := `printf 'TARGET_READY\n'
exec /bin/cat >> "$HOME/target.input"`
	targetInfo, err := broker.Start(t.Context(), broker.Spec{
		ID:      targetID,
		Harness: "fixture",
		Format:  "fixture",
		Dir:     home,
		Env:     os.Environ(),
		Argv:    []string{"/bin/sh", "-c", targetScript},
		Cols:    80,
		Rows:    24,
	})
	if err != nil {
		t.Fatalf("start target: %v", err)
	}
	t.Cleanup(func() { _ = broker.Stop(context.Background(), targetInfo.ID, targetInfo.RunID) })

	const agentPrompt = "VERIFIED-AGENT-SECRET-PROMPT-8821"
	const spoofPrompt = "SPOOFED-NON-ANCESTOR-PROMPT-9932"

	// Start sender managed session whose child process runs App.Send while
	// carrying stale/spoofed AX_SESSION_ID and AX_ORIGIN_CLIENT env vars.
	doneFile := filepath.Join(home, "sender.done")
	senderScript := `AX_SESSION_ID="stale-fake-session" AX_ORIGIN_CLIENT="mcp.aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa" AX_TEST_ORIGIN_TARGET="$TEST_TARGET_ID" AX_TEST_ORIGIN_MODE="send" AX_TEST_ORIGIN_TEXT="$TEST_AGENT_PROMPT" "$TEST_BIN" -test.run='^TestCLISendOriginHelper$' > "$HOME/sender.out" 2>&1
rc=$?
printf '%d' "$rc" > "$HOME/sender.done"
exec /bin/cat >/dev/null`
	senderEnv := append(os.Environ(),
		"TEST_TARGET_ID="+targetID,
		"TEST_AGENT_PROMPT="+agentPrompt,
		"TEST_BIN="+os.Args[0],
	)
	agentSentBefore := time.Now().UTC()
	senderInfo, err := broker.Start(t.Context(), broker.Spec{
		ID:      senderID,
		Harness: "fixture",
		Format:  "fixture",
		Dir:     home,
		Env:     senderEnv,
		Argv:    []string{"/bin/sh", "-c", senderScript},
		Cols:    80,
		Rows:    24,
	})
	if err != nil {
		t.Fatalf("start sender: %v", err)
	}
	t.Cleanup(func() { _ = broker.Stop(context.Background(), senderInfo.ID, senderInfo.RunID) })

	// Wait for sender child helper to finish cleanly.
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		if b, err := os.ReadFile(doneFile); err == nil {
			if strings.TrimSpace(string(b)) != "0" {
				out, _ := os.ReadFile(filepath.Join(home, "sender.out"))
				t.Fatalf("sender helper failed rc=%s out=%s", b, out)
			}
			break
		}
		time.Sleep(30 * time.Millisecond)
	}
	if _, err := os.Stat(doneFile); err != nil {
		out, _ := os.ReadFile(filepath.Join(home, "sender.out"))
		t.Fatalf("sender helper timed out: %s", out)
	}
	agentDoneAt := time.Now().UTC()

	// Spoofing attempt from OUTSIDE sender's process tree, carrying sender's
	// real AX_SESSION_ID, AX_MANAGED_RUN_ID, and forged AX_ORIGIN_CLIENT=mcp.<hex>.
	runExternal := func(mode, text string) {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestCLISendOriginHelper$")
		cmd.Env = append(os.Environ(),
			"AX_SESSION_ID="+senderID,
			"AX_MANAGED_RUN_ID="+senderInfo.RunID,
			caller.Env+"=mcp."+strings.Repeat("a", 32),
			"AX_TEST_ORIGIN_TARGET="+targetID,
			"AX_TEST_ORIGIN_MODE="+mode,
			"AX_TEST_ORIGIN_TEXT="+text,
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("external helper (%s) failed: %v\n%s", mode, err, out)
		}
	}
	runExternal("send", spoofPrompt)
	spoofDoneAt := time.Now().UTC()
	runExternal("no-enter", "cli-staged-only")
	runExternal("interrupt", "")

	// Confirm both messages actually reached target PTY.
	gotInput, _ := os.ReadFile(targetInput)
	if !strings.Contains(string(gotInput), agentPrompt) || !strings.Contains(string(gotInput), spoofPrompt) {
		// Give cat a brief moment to flush buffered input.
		time.Sleep(150 * time.Millisecond)
		gotInput, _ = os.ReadFile(targetInput)
		if !strings.Contains(string(gotInput), agentPrompt) || !strings.Contains(string(gotInput), spoofPrompt) {
			t.Fatalf("target did not receive expected prompts: %q", string(gotInput))
		}
	}

	// Confirm raw prompt texts never appear in message-origin state files.
	originDir := filepath.Join(os.Getenv("XDG_STATE_HOME"), "ax", "message-origin")
	entries, err := os.ReadDir(originDir)
	if err != nil {
		t.Fatalf("ReadDir(%s): %v", originDir, err)
	}
	for _, e := range entries {
		if !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(originDir, e.Name()))
		if err != nil {
			t.Fatal(err)
		}
		for _, secret := range []string{agentPrompt, spoofPrompt, "cli-staged-only"} {
			if strings.Contains(string(raw), secret) {
				t.Fatalf("raw text %q leaked into %s", secret, e.Name())
			}
		}
	}

	ov := messageorigin.Load()
	// 1. Verified managed agent child send -> ("agent", senderID).
	if o, s := ov.Lookup(targetID, 1, agentDoneAt.Add(50*time.Millisecond), agentPrompt); o != messageorigin.OriginAgent || s != senderID {
		t.Fatalf("verified managed agent send = (%q, %q), want (%q, %q) (elapsed=%v)", o, s, messageorigin.OriginAgent, senderID, agentDoneAt.Sub(agentSentBefore))
	}
	// 2. Spoofed non-ancestor CLI send -> ("", "") (never agent, never automation, never human).
	if o, s := ov.Lookup(targetID, 2, spoofDoneAt.Add(50*time.Millisecond), spoofPrompt); o != "" || s != "" {
		t.Fatalf("spoofed CLI send attributed (%q, %q), want empty", o, s)
	}
	// 3. --no-enter staged text -> ("", "").
	if o, s := ov.Lookup(targetID, 3, spoofDoneAt.Add(50*time.Millisecond), "cli-staged-only"); o != "" || s != "" {
		t.Fatalf("--no-enter send attributed (%q, %q), want empty", o, s)
	}
}
