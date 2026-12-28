//go:build unix

package finder

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/service"
	"github.com/agentswitch-org/ax/internal/view"
	"github.com/creack/pty"
)

func TestPickerLocationEditsPTY(t *testing.T) {
	p := mousePicker(t, "stacked")
	root := t.TempDir()
	t.Setenv("HOME", root)
	t.Setenv("AX_CONFIG", filepath.Join(root, "config.toml"))
	t.Setenv("PATH", root)
	t.Setenv("ZELLIJ", "1")
	t.Setenv("ZELLIJ_SOCKET_DIR", root)
	t.Setenv("ZELLIJ_SESSION_NAME", "work")
	t.Setenv("ZELLIJ_PANE_ID", "terminal_1")
	// Both the picker and the Web service use the stock Zellij adapter. Only
	// the external command is replaced; no session on the host is contacted.
	const script = `#!/bin/sh
set -eu
owner=work; extra=''
if [ -f "$HOME/renamed" ]; then owner=work2; fi
if [ -f "$HOME/created" ]; then extra=',{"id":2,"tab_id":2,"tab_name":"api","pane_command":"sh","is_focused":true}'; fi
case "$*" in
  list-sessions*) echo "$owner [Created 1m ago]";;
  "--session $owner action list-panes"*) echo '[{"id":1,"tab_id":1,"tab_name":"main","pane_command":"sh","is_focused":true}'"$extra"']';;
  *) echo "$*" >> "$HOME/actions"
     case "$*" in
       '--session work action new-tab --name api --no-focus') : > "$HOME/created"; echo 2;;
       '--session work action rename-session -- work2') : > "$HOME/renamed";;
       '--session work action move-tab --tab-id 2 left'|'--session work2 action focus-pane-id terminal_2') ;;
       *) exit 1;;
     esac;;
esac
`
	if err := os.WriteFile(filepath.Join(root, "zellij"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	p.Config.Mux = "zellij"
	p.mx = mux.New("zellij")
	if !p.refreshLocations() {
		t.Fatal(p.notice)
	}
	p.focusLocations()
	parent := mux.Location{SessionID: "work", Session: "work"}
	p.chooseLocation(locationRow{Location: parent})
	svc := service.New(service.Options{Mux: p.mx, LoadConfig: func() (config.Config, error) { return p.Config, nil }})
	if err := svc.ChangeLocation(t.Context(), "zellij:another", parent, "rename", "work2", mux.Location{}); err == nil {
		t.Fatal("API renamed a parent in the wrong scope")
	}
	wrong := parent
	wrong.SessionID = "gone"
	if _, err := svc.CreateLocation(t.Context(), wrong, "api"); err == nil {
		t.Fatal("API used a label instead of the pinned ID")
	}
	master, slave, err := pty.Open()
	if err != nil {
		t.Fatal(err)
	}
	defer master.Close()
	defer slave.Close()
	old, err := makeRawInput(slave)
	if err != nil {
		t.Fatal(err)
	}
	defer restoreInput(slave, old)
	stop, done := make(chan struct{}), make(chan struct{})
	cancel, err := startInputReader(slave, p.sc.events, stop, done)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { close(stop); cancel() }()
	press := func(keys string) bool {
		t.Helper()
		if _, err := master.WriteString(keys); err != nil {
			t.Fatal(err)
		}
		return p.handle(recvEv(t, p.sc.events))
	}
	if press("tapi\r") || p.locations.selected.WindowID != "2" || !strings.Contains(view.StripANSI(strings.Join(p.sc.lastFrame, "\n")), "New tab") {
		t.Fatalf("create: %+v, %s", p.locations.selected, p.notice)
	}
	if press("M\r") {
		t.Fatalf("reorder closed picker: %+v, %s", p.locations.selected, p.notice)
	}
	p.chooseLocation(locationRow{Location: parent})
	if press("R2\r") || p.locations.selected.SessionID != "work2" {
		t.Fatalf("rename: %+v, %s", p.locations.selected, p.notice)
	}
	for _, rec := range p.locations.records {
		if rec.SessionID != "work2" || rec.Session != "work2" {
			t.Fatalf("stale parent in history: %+v", rec)
		}
	}
	t.Setenv("ZELLIJ_SESSION_NAME", "work2")
	child := mux.Location{SessionID: "work2", Session: "work2", WindowID: "2", Window: "api"}
	p.chooseLocation(locationRow{Location: child})
	if !press("\r") {
		t.Fatalf("focus: %+v, %s", p.locations.selected, p.notice)
	}
	const want = "--session work action new-tab --name api --no-focus\n--session work action move-tab --tab-id 2 left\n--session work action rename-session -- work2\n--session work2 action focus-pane-id terminal_2\n"
	if got, err := os.ReadFile(filepath.Join(root, "actions")); err != nil || string(got) != want {
		t.Fatalf("native actions: %q, %v", got, err)
	}
}
