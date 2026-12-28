package app

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/agentswitch-org/ax/internal/adopt"
	"github.com/agentswitch-org/ax/internal/axdir"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/session"
)

func TestAntigravityPresencePreventsDuplicateAndAllowsActiveRead(t *testing.T) {
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		t.Skip("Unix presence locks")
	}
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	dir := t.TempDir()
	const id = "00000000-0000-4000-8000-000000000001"
	h := config.Harness{Name: "antigravity", Format: "antigravity"}
	s := session.Session{Details: session.Details{Harness: h.Name, ID: id}, Database: filepath.Join(dir, "conversation_summaries.db")}
	if err := os.Mkdir(filepath.Join(dir, "presence"), 0700); err != nil {
		t.Fatal(err)
	}
	f, err := os.Create(filepath.Join(dir, "presence", id+".lock"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := axdir.Lock(f, false); err != nil {
		t.Fatal(err)
	}
	if err := localAttachPreflight(h, s, "agy"); err == nil || !strings.Contains(err.Error(), "duplicate") {
		t.Fatalf("duplicate not blocked: %v", err)
	}
	if got := filterActive([]session.Session{s}, nil); len(got) != 1 {
		t.Fatal("open conversation missing from --active")
	}
	f.Close()
	if err := localAttachPreflight(h, s, "agy"); err != nil {
		t.Fatalf("abandoned lock should allow resume: %v", err)
	}
	if got := filterActive([]session.Session{s}, nil); len(got) != 0 {
		t.Fatal("abandoned lock counted as active")
	}
}

type agyPreviewMux struct {
	recordingWindowMux
	read string
}

func (m *agyPreviewMux) Inventory() (mux.Inventory, error) {
	return mux.Inventory{Scope: "test", Panes: m.panes}, nil
}

func (m *agyPreviewMux) ReadScreen(target string) (string, error) {
	m.read = target
	return "\x1b[31mGemini\x1b[0m\a\n>\n\n", nil
}

func TestPreviewAntigravityNativeIDBeforeAndAfterIndexing(t *testing.T) {
	isolate(t)
	m := &agyPreviewMux{}
	m.panes = []mux.Pane{{ID: "%5", Cmd: "agy", Locator: "project:1.0", PID: 12,
		Location: mux.Location{Session: "project", SessionID: "$1", Window: "tests", WindowID: "@1"}}}
	rows, _, _, err := adopt.Discover(m, nil, config.Default().HarnessNames())
	if err != nil || len(rows) != 1 || !adopt.IsNativeID(rows[0].ID) {
		t.Fatalf("native discovery: %+v %v", rows, err)
	}
	for _, id := range []string{"", "00000000-0000-4000-8000-000000000001"} {
		m.panes[0].SessionID = id
		got := captureStdout(t, func() { App{mux: m}.Preview([]string{rows[0].ID}) })
		if id == "" {
			id = "not linked"
		}
		if got != "Location: project / tests\nSession: "+id+"\n\nGemini\n>\n" || m.read != "%5" || len(m.focuses) != 0 {
			t.Fatalf("preview %q; read %q; focused %v", got, m.read, m.focuses)
		}
	}
	m.panes[0].PID++
	if _, _, err := adopt.ReadNativeScreen(m, nil, rows[0].ID, config.Default().HarnessNames()); err == nil {
		t.Fatal("reused terminal accepted a stale native ID")
	}
}
