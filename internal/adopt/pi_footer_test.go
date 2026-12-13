package adopt

import (
	"sync"
	"testing"

	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/session"
)

func TestPiFooterReadsOnlyCurrentStats(t *testing.T) {
	const cwd = "/work/ax"
	for _, tc := range []struct{ screen, want string }{
		{cwd + "\n↑669k ↓115k R27M CH98.7% $20.589 (sub) 14.3%/272k (auto)    (openai-codex) gpt-6.2-astra • xhigh", "gpt-6.2-astra"},
		{cwd + " (main) • sample\n0.0%/131k (auto)      (vllm-spark) qwen38-obliteratus-v3-awq\nstatus extension", "qwen38-obliteratus-v3-awq"},
		{cwd + "\n?/272k      provider/model:latest • thinking off", "provider/model:latest"},
		{"someone wrote (openai-codex) gpt-6.2-astra", ""},
		{"/other/cwd\n10%/32k   (someone) bogus", ""},
		{cwd + "\n0.0%/131k (auto)", ""},
		{cwd + "\n10%/32k   no-model", ""},
		{cwd + "\n10%/32k  qwen-trunc", ""},
		{cwd + "\n10%/32k   too-l...", ""},
	} {
		if got := piFooterModel(tc.screen, cwd); got != tc.want {
			t.Errorf("model=%q, want %q for %q", got, tc.want, tc.screen)
		}
	}
}

type modelScreenMux struct {
	inventoryMux
	mu     sync.Mutex
	screen string
	calls  int
	read   string
}

func (m *modelScreenMux) ReadScreen(target string) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.calls++
	m.read = target
	return m.screen, nil
}
func TestDiscoverModelFromExactPiPane(t *testing.T) {
	p := mux.Pane{Agent: "pi", ID: "t2", Locator: "two", Cwd: "/fixture", Location: mux.Location{SessionID: "p", WindowID: "w"}, SessionID: "pending"}
	m := &modelScreenMux{inventoryMux: inventoryMux{inv: mux.Inventory{Scope: t.TempDir(), Panes: []mux.Pane{p}}}, screen: "/fixture\n0.0%/131k (auto)       (provider) small-local"}
	names := map[string]bool{"pi": true}
	rows, _, _, _ := Discover(m, nil, names)
	if len(rows) != 1 || rows[0].Model != "small-local" || !IsNativeID(rows[0].ID) || m.read != "t2" {
		t.Fatal(rows, m.read)
	}
	rows, _, _, _ = Discover(m, rows, names)
	if m.calls != 1 || rows[0].Model != "small-local" {
		t.Fatal("polled a screen on every refresh")
	}
	rows, _, _, _ = Discover(m, []session.Session{{Details: session.Details{ID: "pending", Harness: "pi", Model: "transcript-model"}}}, names)
	if m.calls != 1 || rows[0].Model != "small-local" {
		t.Fatal("stale transcript overrode the live model")
	}
}
