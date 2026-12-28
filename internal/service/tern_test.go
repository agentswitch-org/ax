//go:build !windows

package service

import (
	"errors"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/peerlink"
	"github.com/agentswitch-org/ax/internal/session"
)

func TestTernSessionScreenAndTerminal(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	loc := mux.Location{Instance: "tern::tern:abc-123", SessionID: "1", Session: "work", WindowID: "2", Window: "dev"}
	id := loc.Instance + "-3"
	fm := &fakeMux{active: true, inv: mux.Inventory{
		Scope: "tern:test", Complete: true,
		Panes:   []mux.Pane{{ID: id, Locator: id, Cmd: "agy", Cwd: t.TempDir(), Location: loc}},
		Windows: map[string]mux.LocationRecord{loc.Key(): {Location: loc}},
	}, screens: map[string]string{id: "Live Tern screen\n"}}
	svc := New(Options{
		LoadConfig: func() (config.Config, error) {
			return config.Config{Mux: "all", Harnesses: []config.Harness{{Name: "agy", Format: "antigravity"}}}, nil
		},
		Mux: fm, IndexSessions: func(config.Config) []session.Session { return nil },
	})
	ctx := t.Context()
	snap, err := svc.Snapshot(ctx, ListOptions{})
	if err != nil || len(snap.Sessions) != 1 || snap.Sessions[0].LocationKey != loc.Key() {
		t.Fatalf("native Session: %+v, %v", snap.Sessions, err)
	}
	key := snap.Sessions[0].Key
	rep, err := svc.BuildLocalReport(ctx)
	if err != nil || len(rep.Locations) != 1 || !slices.Equal(rep.Locations[0].Agents, []string{key}) {
		t.Fatalf("native pane lost its Location on relay: %+v, %v", rep.Locations, err)
	}
	_, _, peerLocs := unpackPeerReport("mac", rep)
	if len(peerLocs) != 1 || peerLocs[0].Mux != "tern" || !slices.Equal(peerLocs[0].Agents, []string{"mac/" + key}) {
		t.Fatalf("peer lost native Session: %+v", peerLocs)
	}
	turns, err := svc.Turns(ctx, key, 10, true)
	if err != nil || len(turns) != 1 || turns[0].Role != "screen" || turns[0].Text != "Live Tern screen" {
		t.Fatalf("preview = %+v, %v", turns, err)
	}
	layout, err := svc.SessionTargetLayout(ctx, key)
	if err != nil || layout.Mux != "tern" || !layout.Live || layout.Controllable || len(layout.Panes) != 1 || layout.Panes[0].SessionID != key {
		t.Fatalf("layout = %+v, %v", layout, err)
	}
	shell := loc
	shell.WindowID, shell.Window = "8", "shell"
	snap.Locations = append(snap.Locations, LocationView{
		Key: shell.Key(), Mux: "tern", Live: true, ShellOnly: true,
		Instance: shell.Instance, SessionID: shell.SessionID, WindowID: shell.WindowID,
	})
	layout, err = svc.buildTargetLayout(ctx, config.Config{}, snap, loc, "")
	if err != nil || len(layout.Siblings) != 1 || !layout.Siblings[0].Active || layout.Siblings[0].Agents != 1 {
		t.Fatalf("conversation switcher included a shell tab or missed native pane: %+v, %v", layout.Siblings, err)
	}
	if _, err := svc.PlanLocationTerminal(ctx, locationFromView(peerLocs[0])); !errors.Is(err, errTernTerminal) {
		t.Fatalf("remote Tern attachment: %v", err)
	}
	if _, err := svc.PlanSessionTerminal(ctx, key, TerminalOptions{}); !errors.Is(err, errTernTerminal) {
		t.Fatalf("interactive attachment: %v", err)
	}
	if _, err := svc.PlanLocationTerminal(ctx, loc); !errors.Is(err, errTernTerminal) {
		t.Fatalf("Location attachment: %v", err)
	}
}

// Stateful CLI fixture: both windows reuse the native IDs. Only window 2
// accepts mutations, and the new block appears only after an exact split.
const serviceTernCLI = `#!/bin/sh
set -eu
if [ "$1" = inspect ]; then
  echo '{"clients":[{"kind":"window","window":""},{"kind":"window","window":"2"}]}'
  exit
fi
[ "$2" = --window ] && [ "$4" = --json ] || exit 1
if [ "$1" = ls ]; then
  name=ax:default; added=''; tab=''
  if [ "$3" = 2 ]; then
    name=ax:work
    if [ -f "$HOME/new" ]; then tab=',{"id":5,"name":"new","blocks":[{"id":6,"live":true}]}'; fi
    if [ -f "$HOME/split" ]; then added=',{"id":4,"live":true}'; fi
  fi
  printf '{"sessions":[{"id":1,"name":"%s","shown":true,"tabs":[{"id":2,"name":"dev","blocks":[{"id":3,"live":true,"focused":true}%s]}%s]}],"detached":[]}\n' "$name" "$added" "$tab"
  exit
fi
[ "$1" != process ] || exit 1
[ "$3" = 2 ] || exit 2
printf '%s\n' "$*" >> "$HOME/log"
case "$1" in
  split) [ "$5" = 3 ] && [ "$6" = right ] || exit 3; : > "$HOME/split"; echo '{"session":1,"tab":2,"block":4}';;
  new) [ "$5" = tab ] && [ "$6" = 1 ] || exit 4; : > "$HOME/new"; echo '{"session":1,"tab":5,"block":6}';;
  rename|focus|close) printf '{"block":%s}\n' "$5";;
  kill) printf '{"session":%s}\n' "$6";;
  *) exit 5;;
esac
`

func TestTernHeadlessServiceActions(t *testing.T) {
	root, err := os.MkdirTemp("/tmp", "ax-ts-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(root)
	for _, k := range []string{"TERN_PANE", "TERN_PANE_SOCKET", "TERM_PROGRAM", "TMUX", "AX_ORIGIN_TERN_PANE"} {
		t.Setenv(k, "")
	}
	t.Setenv("PATH", root)
	t.Setenv("HOME", root)
	t.Setenv("AX_CONFIG", filepath.Join(root, "ax.toml"))
	t.Setenv("XDG_STATE_HOME", root)
	t.Setenv("TERN_EXE", filepath.Join(root, "tern"))
	t.Setenv("TERN_DAEMON_SOCKET", filepath.Join(root, "d.sock"))
	ln, err := net.Listen("unix", os.Getenv("TERN_DAEMON_SOCKET"))
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	if err := os.WriteFile(os.Getenv("TERN_EXE"), []byte(serviceTernCLI), 0700); err != nil {
		t.Fatal(err)
	}
	cfg := config.Default()
	cfg.Mux = "all"
	cfg.Muxes = nil
	cfg.NodeID = "tern-fixture"
	cfg.Harnesses = []config.Harness{
		{Name: "claude", Format: "claude", Launch: "claude {args}", ResumeArgv: []string{"claude", "--resume", "{transcript}"}},
		{Name: "codex", Format: "codex", Glob: config.StringList{filepath.Join(root, "sessions", "*", "*", "*", "rollout-*.jsonl")}, ResumeArgv: []string{"codex", "resume", "{id}"}},
	}
	const sid = "11111111-1111-4111-8111-111111111111"
	src := session.Session{Details: session.Details{ID: sid, Harness: "claude", Dir: root}, Format: "claude", File: filepath.Join(root, sid+".jsonl")}
	if err := os.WriteFile(src.File, []byte(`{"type":"user","uuid":"u1","timestamp":"2026-12-16T05:00:00Z","message":{"role":"user","content":"Tern history"}}`+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	svc := New(Options{LoadConfig: func() (config.Config, error) { return cfg, nil }, IndexSessions: func(config.Config) []session.Session { return []session.Session{src} }})
	ctx := t.Context()
	rep, err := svc.BuildLocalReport(ctx)
	if err != nil || !slices.Contains(rep.ActiveMuxes, "tern") || !rep.Capability.TernLocations {
		t.Fatalf("report: %+v, %v", rep, err)
	}
	_, _, locations := unpackPeerReport("mac", rep)
	var loc mux.Location
	for _, v := range locations {
		if v.Session == "ax:work" && v.WindowID == "2" && v.Mux == "tern" {
			loc = locationFromView(v)
			loc.Instance = strings.TrimPrefix(loc.Instance, "mac::")
		}
	}
	if !strings.HasPrefix(loc.Instance, "tern::tern:") {
		t.Fatalf("missing second Tern window: %+v", locations)
	}
	if id, err := svc.FocusLocation(ctx, loc); err != nil || id != loc.Instance+"-3" {
		t.Fatalf("focus = %q, %v", id, err)
	}
	parent := loc
	parent.WindowID, parent.Window = "", ""
	created, err := svc.CreateLocation(ctx, parent, "new")
	if err != nil || created.ParentKey() != parent.ParentKey() || created.WindowID != "5" {
		t.Fatalf("create = %+v, %v", created, err)
	}
	for _, verb := range []string{"rename", "close"} {
		if err := svc.ChangeLocation(ctx, "", created, verb, "renamed", mux.Location{}); err != nil {
			t.Fatal(err)
		}
	}
	_, m, err := svc.configAndMux()
	if err != nil {
		t.Fatal(err)
	}
	// The tab appeared after the picker accepted a closed destination.
	// A shell must carry CreateOnly all the way to Tern's locked snapshot.
	for _, command := range []string{"", "fixture"} {
		before, err := os.ReadFile(filepath.Join(root, "log"))
		if err != nil {
			t.Fatal(err)
		}
		err = LaunchInteractiveWindow(cfg, m, parent, "new", "", mux.AgentPlacement{Command: command, CreateOnly: true})
		if err == nil || !strings.Contains(err.Error(), "Location changed") {
			t.Fatalf("duplicate Tern tab for command %q: %v", command, err)
		}
		after, err := os.ReadFile(filepath.Join(root, "log"))
		if err != nil || !slices.Equal(before, after) {
			t.Fatalf("collision mutated Tern: %s, %v", after, err)
		}
	}
	if err := m.Open(root, "new", "run", "", "tern::ax:work", true); err != nil {
		t.Fatal(err)
	}
	dst := toTargetLocation(loc)
	launch, err := svc.Launch(ctx, LaunchOptions{Harness: "claude", Dir: root, Location: &dst})
	if err != nil || launch.PaneID != loc.Instance+"-4" || launch.Location == nil || launch.Location.ToMux().Key() != loc.Key() {
		t.Fatalf("launch = %+v, %v", launch, err)
	}
	if err := svc.Resume(ctx, ResumeOptions{ID: sid, Location: &dst, NoFocus: true}); err != nil {
		t.Fatal(err)
	}
	fork, err := svc.Fork(ctx, ForkOptions{ID: sid, Harness: "codex", Dir: root, Location: &dst})
	if err != nil || !fork.Launched || fork.Location == nil || fork.Location.ToMux().Key() != loc.Key() || fork.PaneID != loc.Instance+"-4" {
		t.Fatalf("fork = %+v, %v", fork, err)
	}
	log, err := os.ReadFile(filepath.Join(root, "log"))
	if err != nil || strings.Count(string(log), "split --window 2 --json 3 right") != 3 || !strings.Contains(string(log), sid) || !strings.Contains(string(log), fork.ID) || !strings.Contains(string(log), launch.ID) {
		t.Fatalf("placement commands: %q, %v", log, err)
	}
	if turns, err := svc.Turns(ctx, sid, 10, true); err != nil || len(turns) != 1 || turns[0].Text != "Tern history" {
		t.Fatalf("history: %+v, %v", turns, err)
	}
	for _, inst := range []string{"other::" + loc.Instance, "tmux::1:2", "", strings.TrimPrefix(loc.Instance, "tern::")} {
		_, err := svc.LocalRelayLocation(ctx, peerlink.MethodTernLocation, peerlink.LocationReq{Verb: "close", Location: peerlink.TargetLocation{Instance: inst, SessionID: "1"}})
		if !errors.Is(err, ErrInvalidInput) {
			t.Fatalf("accepted non-local address %q: %v", inst, err)
		}
	}
}
