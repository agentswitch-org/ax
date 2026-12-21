package app

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/axdir"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/finder"
	"github.com/agentswitch-org/ax/internal/live"
	"github.com/agentswitch-org/ax/internal/meta"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/session"
)

func TestCurrentVerifiedOriginOrLast(t *testing.T) {
	loc := mux.Location{Instance: "tmux::1:2", SessionID: "$1", WindowID: "@2"}
	link := loc
	link.SessionID = "$2"
	p := mux.Pane{ID: "tmux::%3", Location: link, SessionID: "here", SessionVerified: true}
	v := finder.View{Inventory: &mux.Inventory{Origin: loc, OriginPane: p.ID, LiveSessions: map[string]mux.Pane{"here": p}},
		Sessions: []session.Session{
			{Details: session.Details{ID: "recent", Archived: true}, LastOpened: time.Now()},
			{Details: session.Details{ID: "here", Name: "dev", Harness: "pi", Title: "test", Dir: "work"}},
		}}
	want := currentReport{ID: "here", Name: "dev", Harness: "pi", Title: "test", Dir: "work", Source: "origin", Live: true}
	if got, err := resolveCurrent(v, true); err != nil || got != want {
		t.Fatalf("linked origin: %+v %v", got, err)
	}
	p.SessionVerified, p.Tag, p.Start, p.Cwd = false, "here", "pi --session here", "work"
	v.Inventory.LiveSessions["here"] = p
	if _, err := resolveCurrent(v, false); err == nil {
		t.Fatal("accepted a stale tag or command")
	}
	v.Inventory.OriginPane = "tmux::%shell"
	if got, err := resolveCurrent(v, true); err != nil || got.ID != "recent" || got.Source != "last_opened" || got.Live {
		t.Fatalf("shell fallback: %+v %v", got, err)
	}
	v.Sessions[0].LastOpened = time.Time{}
	if _, err := resolveCurrent(v, true); err == nil {
		t.Fatal("invented a recent Session")
	}
}

type currentMux struct {
	recordingWindowMux
	origin mux.Location
	shell  bool
}

func (m *currentMux) Inventory() (mux.Inventory, error) {
	pane := "%1"
	if m.shell {
		pane = "%2"
	}
	return mux.Inventory{Scope: "tmux:fixture", Complete: true, Origin: m.origin, OriginPane: pane,
		Windows: map[string]mux.LocationRecord{m.origin.Key(): {Location: m.origin}}, Panes: m.Panes()}, nil
}

func TestCurrentAndListPreSaveOMP(t *testing.T) {
	home := isolate(t)
	pid := os.Getpid()
	if live.ProcessStartedAt(pid).IsZero() {
		t.Skip("requires process birth tokens")
	}
	const id = "10000000-0000-4000-8000-000000000003"
	root := axdir.State("omp-tui")
	if err := live.StartOMP(id, pid); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, fmt.Sprint(pid)), []byte(id+"\t"+id), 0600); err != nil {
		t.Fatal(err)
	}
	m := &currentMux{origin: mux.Location{Instance: "1:2", SessionID: "$1", WindowID: "@2"}}
	m.panes = []mux.Pane{{Location: m.origin, ID: "%1", PID: pid, Agent: "omp", Cmd: "19.8.6", Cwd: home, Locator: "work:1.0"}}
	mux.IdentifyPanes(m.panes, config.Default().Harnesses)
	a := App{mux: m}
	out := captureStdout(t, func() { a.List([]string{"--all", "--json"}) })
	var list struct {
		Sessions []struct{ ID, State, Harness string }
	}
	if err := json.Unmarshal([]byte(out), &list); err != nil || len(list.Sessions) != 1 || list.Sessions[0].ID != id || list.Sessions[0].State != "live" || list.Sessions[0].Harness != "omp" {
		t.Fatalf("pre-save list: %s %v", out, err)
	}
	if got := captureStdout(t, func() { a.Current(nil) }); got != id+"\n" {
		t.Fatalf("plain current: %q", got)
	}
	t.Setenv("PATH", t.TempDir())
	osc := captureStderr(t, func() {
		out = captureStdout(t, func() { a.Current([]string{"--json", "--last", "--yank"}) })
	})
	var got currentReport
	if err := json.Unmarshal([]byte(out), &got); err != nil || got.ID != id || got.Source != "origin" || !got.Live || got.Harness != "omp" || got.Dir != home {
		t.Fatalf("current: %q %v", out, err)
	}
	if osc != "\x1b]52;c;"+base64.StdEncoding.EncodeToString([]byte(id))+"\x07" {
		t.Fatalf("clipboard: %q", osc)
	}
	if err := meta.SaveOpened(id, time.Now()); err != nil {
		t.Fatal(err)
	}
	m.shell = true
	out = captureStdout(t, func() { a.Current([]string{"--last", "--json"}) })
	if err := json.Unmarshal([]byte(out), &got); err != nil || got.ID != id || got.Source != "last_opened" || !got.Live {
		t.Fatalf("shell fallback before first save: %q %v", out, err)
	}
}
