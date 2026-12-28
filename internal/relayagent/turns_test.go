package relayagent

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/agentswitch-org/ax/internal/adopt"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/peerlink"
	"github.com/agentswitch-org/ax/internal/service"
	"github.com/agentswitch-org/ax/internal/session"
)

type turnsMux struct {
	mux.Multiplexer
	panes       []mux.Pane
	onInventory func()
}

func (m *turnsMux) Active() bool { return true }

func (m *turnsMux) Inventory() (mux.Inventory, error) {
	if m.onInventory != nil {
		m.onInventory()
	}
	return mux.Inventory{Panes: m.panes, Complete: true}, nil
}

func TestRelayTurnsIdentity(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XDG_STATE_HOME", dir)
	const launch = "10000000-0000-4000-8000-000000000001"
	h := config.Harness{Name: "codex", Format: "codex"}
	if err := adopt.RecordLaunchHandle(launch, h); err != nil {
		t.Fatal(err)
	}
	saved := func(id, text string) session.Session {
		t.Helper()
		file := filepath.Join(dir, id+".jsonl")
		data := `{"type":"response_item","payload":{"type":"message","role":"user","content":"older"}}
{"type":"response_item","payload":{"type":"message","role":"assistant","content":"` + text + `"}}
`
		if err := os.WriteFile(file, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
		return session.Session{Details: session.Details{ID: id, Harness: h.Name}, Format: h.Format, File: file}
	}
	m := &turnsMux{Multiplexer: mux.New("none")}
	row := saved(launch, "original reply")
	svc := service.New(service.Options{
		LocalOnly: true, Mux: m,
		LoadConfig:    func() (config.Config, error) { return config.Config{Harnesses: []config.Harness{h}}, nil },
		IndexSessions: func(config.Config) []session.Session { return []session.Session{row} },
	})
	a := &Agent{opts: Options{Service: svc}}
	read := func(id string, historyOnly bool) (any, error) {
		t.Helper()
		payload, err := json.Marshal(peerlink.TurnsReq{SessionID: id, Limit: 1, HistoryOnly: historyOnly})
		if err != nil {
			t.Fatal(err)
		}
		return a.handleRPC(t.Context(), peerlink.MethodTurns, payload)
	}
	check := func(id, resolved, text string, historyOnly bool) {
		t.Helper()
		got, err := read(id, historyOnly)
		if err != nil {
			t.Fatalf("turns(%q): %v", id, err)
		}
		res := got.(peerlink.TurnsRes)
		if res.ResolvedID != resolved || len(res.Turns) != 1 || res.Turns[0].Text != text || historyOnly && !res.LiveStatus.Empty() {
			t.Fatalf("turns(%q) = %+v, want resolved_id=%q and %q", id, res, resolved, text)
		}
	}

	// Resolve the launch in a second RPC while the exact read collects live
	// status. A post-read alias lookup would relabel the original transcript.
	m.onInventory = func() {
		m.onInventory = nil
		row = saved("saved-1", "new reply")
		m.panes = []mux.Pane{{
			ID: "%2", Locator: "work:1.0", Location: mux.Location{SessionID: "$1", WindowID: "@1"},
			Cmd: h.Name, Agent: h.Name, Tag: launch, SessionID: row.ID, SessionVerified: true,
		}}
		check(launch, row.ID, "new reply", true)
	}
	check(launch, "", "original reply", false)
	m.panes = nil
	check(launch, "saved-1", "new reply", true)
	check("saved-1", "", "new reply", true)

	// A stale ID or cached alias must not select a longer surviving ID.
	row = saved("saved-10", "unrelated reply")
	for _, id := range []string{"unknown", "saved-", "saved-1", launch} {
		got, err := read(id, true)
		var rpc *peerlink.RPCError
		if got != nil || !errors.As(err, &rpc) || rpc.Code != peerlink.ErrCodeNotFound {
			t.Errorf("turns(%q) = %+v, %v; want no history and not found", id, got, err)
		}
	}
}
