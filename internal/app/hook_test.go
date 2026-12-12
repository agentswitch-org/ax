package app

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/state"
)

func TestInstallClaudeHookSelfHeals(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	cfgDir := filepath.Join(home, ".claude")
	if err := os.MkdirAll(cfgDir, 0o755); err != nil {
		t.Fatal(err)
	}

	seed := map[string]any{"hooks": map[string]any{
		"Stop": []any{
			map[string]any{"hooks": []any{map[string]any{"type": "command", "command": "ax hookstate idle"}}},
			map[string]any{"hooks": []any{map[string]any{"type": "command", "command": "my-own-logger"}}},
		},
	}}
	data, _ := json.MarshalIndent(seed, "", "  ")
	path := filepath.Join(cfgDir, "settings.json")
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}

	if err := installClaudeHook(); err != nil {
		t.Fatal(err)
	}
	if err := installClaudeHook(); err != nil {
		t.Fatal(err)
	}

	out, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatal(err)
	}
	cmds := stopCommands(t, got)
	assertHas(t, cmds, "ax hookstate stop")
	assertHas(t, cmds, "my-own-logger")
	assertLacks(t, cmds, "ax hookstate idle")
	if n := countOf(cmds, "ax hookstate stop"); n != 1 {
		t.Fatalf("ax hookstate stop appears %d times, want exactly 1", n)
	}
}

func stopCommands(t *testing.T, settings map[string]any) []string {
	t.Helper()
	hooks, _ := settings["hooks"].(map[string]any)
	list, _ := hooks["Stop"].([]any)
	var out []string
	for _, g := range list {
		gm, _ := g.(map[string]any)
		hs, _ := gm["hooks"].([]any)
		for _, h := range hs {
			hm, _ := h.(map[string]any)
			if c, ok := hm["command"].(string); ok {
				out = append(out, c)
			}
		}
	}
	return out
}

func countOf(xs []string, want string) int {
	n := 0
	for _, x := range xs {
		if x == want {
			n++
		}
	}
	return n
}

func assertHas(t *testing.T, xs []string, want string) {
	t.Helper()
	if countOf(xs, want) == 0 {
		t.Fatalf("missing %q in %v", want, xs)
	}
}

func assertLacks(t *testing.T, xs []string, bad string) {
	t.Helper()
	if countOf(xs, bad) != 0 {
		t.Fatalf("stale %q still present in %v", bad, xs)
	}
}

func TestHookStateUsesNativeSessionIDAndDeduplicatesAttention(t *testing.T) {
	isolate(t)
	writeAppCfg(t, "notify = 'bell'\n")
	t.Setenv("AX_SESSION_ID", "environment-id")
	path := filepath.Join(t.TempDir(), "hook.json")
	if err := os.WriteFile(path, []byte(`{"session_id":"native-id"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	old := os.Stdin
	t.Cleanup(func() { os.Stdin = old })
	fire := func(activity string) string {
		file, err := os.Open(path)
		if err != nil {
			t.Fatal(err)
		}
		defer file.Close()
		os.Stdin = file
		return captureStderr(t, func() { App{}.HookState([]string{activity}) })
	}
	if got := fire("blocked"); got != "\a" {
		t.Fatalf("attention event = %q", got)
	}
	if !state.Blocked("native-id") || state.Blocked("environment-id") {
		t.Fatal("hook targeted the wrong session")
	}
	if got := fire("blocked"); got != "" {
		t.Fatalf("duplicate notification = %q", got)
	}
	fire("working")
	if got := fire("blocked"); got != "\a" {
		t.Fatalf("new attention event = %q", got)
	}
	fire("stop")
	runtime := func() state.Runtime {
		return state.ComputeAll([]session.Session{{Details: session.Details{ID: "native-id"}}}, map[string]string{"native-id": "fixture-pane"})["native-id"]
	}
	if r := runtime(); state.Terminal("native-id") || state.Blocked("native-id") || r.Activity != state.Idle || r.StoppedAt.IsZero() {
		t.Fatalf("expected a turn stop, not a concluded session: %+v", r)
	}
	fire("working")
	if r := runtime(); !r.StoppedAt.IsZero() || r.Activity != state.Working {
		t.Fatalf("resume kept stop: %+v", r)
	}
	fire("idle")
	if !runtime().StoppedAt.IsZero() {
		t.Fatal("subagent idle hook reported a parent stop")
	}
}

func TestHookStateOnlyAlertsForActionableNotifications(t *testing.T) {
	isolate(t)
	writeAppCfg(t, "notify = 'bell'\n")
	old := os.Stdin
	t.Cleanup(func() { os.Stdin = old })
	send := func(kind string) string {
		t.Helper()
		file, err := os.CreateTemp(t.TempDir(), "notification")
		if err != nil {
			t.Fatal(err)
		}
		defer file.Close()
		if err := json.NewEncoder(file).Encode(map[string]string{"session_id": "fixture", "hook_event_name": "Notification", "notification_type": kind}); err != nil {
			t.Fatal(err)
		}
		if _, err := file.Seek(0, 0); err != nil {
			t.Fatal(err)
		}
		os.Stdin = file
		return captureStderr(t, func() { App{}.HookState([]string{"blocked"}) })
	}
	for _, actionable := range []string{"permission_prompt", "elicitation_dialog"} {
		if err := state.WriteHook("fixture", "stop"); err != nil {
			t.Fatal(err)
		}
		for _, kind := range []string{"idle_prompt", "auth_success", "task_complete", ""} {
			if got := send(kind); got != "" || state.Blocked("fixture") {
				t.Fatalf("%q created a false wait or fired a bell %q", kind, got)
			}
		}
		if got := send(actionable); got != "\a" || !state.Blocked("fixture") {
			t.Fatalf("%q didn't create a wait: %q", actionable, got)
		}
		if got := send("idle_prompt"); got != "" || !state.Blocked("fixture") {
			t.Fatal("idle reminder changed a real request")
		}
	}
}

func TestInstallClaudeHookPreservesMixedGroups(t *testing.T) {
	home := isolate(t)
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	path := filepath.Join(home, ".claude", "settings.json")
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	seed := `{"permissions":{"allow":["Read"]},"hooks":{"Stop":[{"matcher":"fixture","timeout":12,"hooks":[{"type":"command","command":"ax hookstate idle"},{"type":"command","command":"my-own-logger","timeout":7},{"type":"command","command":"echo 'ax hookstate stop'"},{"type":"command","command":"ax hookstate stop; my-own-logger"},{"type":"prompt","prompt":"ax hookstate stop"}]}]}}`
	if err := os.WriteFile(path, []byte(seed), 0600); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := installClaudeHook(); err != nil {
			t.Fatal(err)
		}
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatal(err)
	}
	commands := stopCommands(t, got)
	for _, want := range []string{"my-own-logger", "echo 'ax hookstate stop'", "ax hookstate stop; my-own-logger", "ax hookstate stop"} {
		if countOf(commands, want) != 1 {
			t.Fatalf("command %q missing or duplicated: %v", want, commands)
		}
	}
	assertLacks(t, commands, "ax hookstate idle")
	groups := got["hooks"].(map[string]any)["Stop"].([]any)
	group := groups[0].(map[string]any)
	handlers := group["hooks"].([]any)
	if group["matcher"] != "fixture" || group["timeout"] != float64(12) || len(handlers) != 4 || handlers[0].(map[string]any)["timeout"] != float64(7) || handlers[3].(map[string]any)["prompt"] != "ax hookstate stop" {
		t.Fatalf("unrelated hook settings changed: %s", data)
	}
	if got["permissions"].(map[string]any)["allow"].([]any)[0] != "Read" {
		t.Fatalf("permissions changed: %s", data)
	}
}

func TestInstallClaudeHookUsesConfiguredDirectory(t *testing.T) {
	home := isolate(t)
	root := filepath.Join(t.TempDir(), "custom claude")
	t.Setenv("CLAUDE_CONFIG_DIR", root)
	if err := installClaudeHook(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(root, "settings.json")); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(home, ".claude", "settings.json")); !os.IsNotExist(err) {
		t.Fatalf("default settings were touched: %v", err)
	}
}

func TestInstallClaudeHookRejectsInvalidSettingsWithoutChanges(t *testing.T) {
	for _, original := range []string{"null", "[]", "{", `{"hooks":"invalid"}`, `{"hooks":{"Stop":"invalid"}}`} {
		t.Run(original, func(t *testing.T) {
			root := t.TempDir()
			t.Setenv("CLAUDE_CONFIG_DIR", root)
			path := filepath.Join(root, "settings.json")
			if err := os.WriteFile(path, []byte(original), 0600); err != nil {
				t.Fatal(err)
			}
			if err := installClaudeHook(); err == nil {
				t.Fatal("accepted invalid settings")
			}
			data, err := os.ReadFile(path)
			if err != nil || string(data) != original {
				t.Fatalf("original settings changed: %q, %v", data, err)
			}
		})
	}
}
