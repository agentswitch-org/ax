//go:build darwin || linux

package app

import (
	"encoding/json"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/axdir"
	"github.com/agentswitch-org/ax/internal/broker"
	"github.com/agentswitch-org/ax/internal/finder"
	"github.com/agentswitch-org/ax/internal/live"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/service"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/google/uuid"
)

func TestCurrentTernWindowCopy(t *testing.T) {
	home := isolate(t)
	t.Chdir(home)
	ln, err := net.Listen("unix", "tern.sock")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	const handle, block = "4503599627632642", "18014398509481986"
	for _, k := range []string{"TMUX", "TMUX_PANE", "AX_ORIGIN_TERN_PANE", "AX_SESSION_ID", "REX_BLOCK", "AX_REX_ORIGIN"} {
		t.Setenv(k, "")
	}
	t.Setenv("TERM_PROGRAM", "tern")
	t.Setenv("TERN_WINDOW_KEY", "fixture")
	t.Setenv("TERN_PANE_SOCKET", filepath.Join(home, "tern.sock"))
	t.Setenv("TERN_EXE", filepath.Join(home, "tern"))
	t.Setenv("TERN_PANE", handle)
	t.Setenv("AX_TERN_COPY", "origin")
	t.Setenv("FG", strconv.Itoa(os.Getpid()))
	const raw = `{"sessions":[{"id":1,"shown":true,"tabs":[
		{"id":2,"shown":true,"blocks":[{"id":18014398509481986,"live":true,"focused":true},{"id":7,"live":true}]},
		{"id":8,"blocks":[{"id":9,"live":true,"focused":true}]}]}],"detached":[]}`
	t.Setenv("REPORT", raw)
	const script = `#!/bin/sh
set -eu
[ "$2 $3 $4" = "--window fixture --json" ]
case "$1" in
  ls) printf '%s\n' "$REPORT" ;;
  process) [ "$5" = "18014398509481986" ] && printf '{"pane":%s,"group":%s}\n' "$5" "$FG" ;;
  *) exit 1 ;;
esac
`
	if err := os.WriteFile(os.Getenv("TERN_EXE"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	inv, err := mux.New("tern").(mux.Inspector).Inventory()
	if err != nil || !strings.HasSuffix(inv.OriginPane, "-"+block) {
		t.Fatalf("opaque window origin: %q %v", inv.OriginPane, err)
	}
	p := &inv.Panes[0]
	p.SessionID, p.SessionVerified, p.Cmd = "A", true, "claude"
	inv.LiveSessions = map[string]mux.Pane{"A": *p}
	v := finder.View{Inventory: &inv, Sessions: []session.Session{
		{Details: session.Details{ID: "B"}, LastOpened: time.Now()},
		{Details: session.Details{ID: "A"}},
	}}
	for _, hint := range []string{block, handle} {
		t.Setenv("TERN_PANE", hint)
		if got, err := resolveCurrent(v, false); err != nil || got.ID != "A" || got.Source != "origin" {
			t.Fatalf("focus A, recent B: %+v %v", got, err)
		}
	}
	reject := func(why string) {
		t.Helper()
		if got, err := resolveCurrent(v, false); err == nil {
			t.Fatalf("%s copied %+v", why, got)
		}
	}
	t.Setenv("TERN_PANE", "7")
	reject("handle belongs to another live block")
	t.Setenv("TERN_PANE", handle)
	t.Setenv("FG", "0")
	reject("unknown foreground")
	t.Setenv("FG", strconv.Itoa(os.Getpid()))
	for _, report := range []string{
		`{}`, strings.Replace(raw, `"shown":true`, `"shown":false`, 1),
		strings.Replace(raw, `"id":7`, `"id":7,"focused":true`, 1),
		strings.Replace(raw, `"live":true`, `"live":false`, 1),
		strings.Replace(raw, `"id":18014398509481986`, `"id":10`, 1),
	} {
		t.Setenv("REPORT", report)
		reject("no unique unchanged visible source")
	}
	t.Setenv("REPORT", raw)
	delete(inv.LiveSessions, "A")
	reject("unverified harness")
	t.Setenv("AX_TERN_COPY", "prompt")
	reject("prompt hint on unverified harness")
	p.SessionID, p.SessionVerified, p.Cmd = "", false, "zsh"
	if got, err := resolveCurrent(v, false); err != nil || got.ID != "B" || got.Source != "last_opened" {
		t.Fatalf("confirmed shell: %+v %v", got, err)
	}
	t.Setenv("AX_TERN_COPY", "origin")
	reject("shell without prompt")
	t.Setenv("AX_TERN_COPY", "")
	inv.OriginPane = ""
	if got, err := resolveCurrent(v, true); err != nil || got.ID != "B" || got.Source != "last_opened" {
		t.Fatalf("explicit --last: %+v %v", got, err)
	}
}

func TestCurrentManagedSwitchWithoutViewer(t *testing.T) {
	home := isolate(t)
	writeAppCfg(t, "offline=true\nauto_stores=false\nmux='none'\n")
	launch, active := uuid.NewString(), uuid.NewString()
	t.Setenv("AX_TEST_PICKER_SESSION", launch)
	t.Setenv("AX_TEST_PICKER_ACTION", "current")
	t.Setenv("AX_TEST_PICKER_EXE", os.Args[0])
	t.Setenv("AX_SESSION_ID", launch)
	t.Setenv("PATH", home)
	// The intermediate shell scrubs the launch environment. Neither it nor
	// the caller has a mux, a viewer or access to ps through PATH.
	const script = `read -r line || exit 1
unset AX_SESSION_ID
/bin/sh -c '"$AX_TEST_PICKER_EXE" -test.run="^TestManagedPickerClient$"; exit $?' > "$HOME/out" 2>&1
/bin/mv "$HOME/out" "$HOME/origin"
exec /bin/cat`
	info, err := broker.Start(t.Context(), broker.Spec{ID: launch, Harness: "omp", Dir: home,
		Env: os.Environ(), Argv: []string{"/bin/sh", "-c", script}})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		for _, run := range broker.List() {
			if run.RunID == info.RunID {
				_ = broker.Stop(t.Context(), run.ID, run.RunID)
			}
		}
	}()
	if err := live.StartOMP(launch, info.PID); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(axdir.StatePath("omp-tui", fmt.Sprint(info.PID)), []byte(launch+"\t"+active), 0600); err != nil {
		t.Fatal(err)
	}
	if run, ok := broker.Lookup(active); !ok || run.RunID != info.RunID || len(run.Clients) != 0 {
		t.Fatalf("switched supervisor: %+v", run)
	}
	if err := broker.Send(t.Context(), active, info.RunID, "go", true, false); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(4 * time.Second)
	for {
		f, err := os.Open(filepath.Join(home, "origin"))
		if err == nil {
			defer f.Close()
			var got currentReport
			if err := json.NewDecoder(f).Decode(&got); err != nil || got.ID != active || got.Source != "origin" || !got.Live {
				t.Fatalf("current after /new: %+v, %v", got, err)
			}
			break
		}
		if !os.IsNotExist(err) || time.Now().After(deadline) {
			t.Fatal(err)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestCurrentRequiresUniqueCallerAndSession(t *testing.T) {
	isolate(t)
	const native = "pane-0123456789abcdef01234567"
	id := uuid.NewString()
	loc := mux.Location{Instance: "tern:test", SessionID: "1", WindowID: "2"}
	p := mux.Pane{ID: "3", Location: loc, Agent: "omp", PID: os.Getppid()}
	inv := &mux.Inventory{Origin: loc, OriginPane: p.ID, LiveSessions: map[string]mux.Pane{native: p}}
	v := finder.View{Inventory: inv, OMPViews: service.OMPViews{id: {NativeID: native}},
		Sessions: []session.Session{{Details: session.Details{ID: id, Harness: "omp"}}}}
	if got, err := resolveCurrent(v, false); err != nil || got.ID != id || got.Source != "origin" {
		t.Fatalf("writer: %+v, %v", got, err)
	}
	reject := func(reason string, last bool) {
		t.Helper()
		if got, err := resolveCurrent(v, last); err == nil {
			t.Fatalf("%s selected %+v", reason, got)
		}
	}
	inv.OriginPane = "sibling"
	reject("wrong pane", false)
	inv.OriginPane = p.ID
	v.OMPViews["other"] = service.OMPDisplay{NativeID: native}
	reject("ambiguous journal", false)
	delete(v.OMPViews, "other")
	p.PID = os.Getpid()
	inv.LiveSessions[native] = p
	reject("not an ancestor", false)
	p.PID = os.Getppid()
	inv.LiveSessions[native] = p
	if err := live.StartOMP(id, p.PID); err != nil {
		t.Fatal(err)
	}
	reject("route cleared during switch", false)
	p.SessionVerified, p.SessionID = true, id
	inv.LiveSessions[native] = p
	v.OMPViews = nil
	v.Sessions[0].ID, v.Sessions[0].LivePane = native, p.ID
	reject("stale verified flag", false)
	p.SessionVerified, p.SessionID = false, ""
	inv.LiveSessions[native] = p
	v.Sessions[0].LastOpened = time.Now()
	reject("recent pane handle", true)
	v.Sessions[0].ManagedRun = &broker.Info{PID: os.Getppid()}
	v.Sessions = append(v.Sessions, v.Sessions[0])
	reject("multiple managed claims", false)
}
