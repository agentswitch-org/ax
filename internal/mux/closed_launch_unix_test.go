//go:build darwin || linux

package mux

import (
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/agentswitch-org/ax/internal/config"
)

// Exercise the real composite, native placement lock, strict resolution and
// command payload. Only the external Rex executable is replaced.
func TestClosedLaunchCompositeRex(t *testing.T) {
	root := t.TempDir()
	t.Setenv("HOME", root)
	t.Setenv("XDG_STATE_HOME", root)
	t.Setenv("AX_CONFIG", filepath.Join(root, "config.toml"))
	sock := filepath.Join(root, "rex.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	r := rexMux{endpoint: "unix://" + sock, generation: "rex:server", exe: filepath.Join(root, "rex")}
	r.socket, err = rexSocket(r.endpoint)
	if err != nil {
		t.Fatal(err)
	}
	const script = `#!/bin/sh
set -eu
sid=session:10000000-0000-4000-8000-000000000001
wid=window:20000000-0000-4000-8000-000000000002
bid=block:30000000-0000-4000-8000-000000000003
case "$4:$6" in
 do:*)
   if [ "$MODE" = missing ]; then echo '{"count":0,"complete":true}'; exit; fi
   wins='[]'
   if [ -f "$HOME/race" ]; then wins='[{"id":"'"$wid"'","label":"review"}]'; fi
   echo '{"count":1,"complete":true,"sessions":[{"id":"'"$sid"'","label":"work","windows":'"$wins"'}]}' ;;
 api:session.new_window|api:session.create)
   echo "$6" >> "$HOME/requests"; cat >> "$HOME/requests"
   win='{"window_id":"'"$wid"'","block_ids":["'"$bid"'"]}'
   if [ "$6" = session.create ]; then echo '{"session_id":"'"$sid"'","initial_windows":['"$win"']}'; else echo "$win"; fi ;;
 api:session.view)
   echo '{"session_id":"'"$sid"'","label":"work","windows":[{"window_id":"'"$wid"'","label":"review","layers":[{"blocks":[{"block_id":"'"$bid"'"}]}]}]}' ;;
 *) echo "$6" >> "$HOME/requests"; exit 1 ;;
esac
`
	if err := os.WriteFile(r.exe, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	old := Location{Instance: r.generation, SessionID: "session:10000000-0000-4000-8000-000000000001", Session: "work", WindowID: "window:20000000-0000-4000-8000-000000000009", Window: "review"}
	other := &stubCompositeMux{active: true, hasWindows: true, inv: Inventory{Scope: "tmux:primary", Complete: true, Windows: map[string]LocationRecord{}}}
	other.inv.add(Location{Instance: "tm", SessionID: "$1", Session: "work", WindowID: "@4", Window: "review"}, "")
	m := newCompositeMembers([]compositeMember{{"tmux", other}, {"rex", r}})
	for _, mode := range []string{"missing", "surviving", "unrelated incomplete", "unrelated offline", "changed socket", "race"} {
		t.Run(mode, func(t *testing.T) {
			t.Setenv("MODE", mode)
			log := filepath.Join(root, "requests")
			t.Cleanup(func() { os.Remove(log) })
			saved := old
			if mode == "missing" {
				saved.SessionID = "session:10000000-0000-4000-8000-000000000009"
			}
			if _, err := EditLocationHistory(r.scope(), func(rows map[string]LocationRecord) bool {
				rows[saved.Key()] = LocationRecord{Location: saved, Agents: []string{"stopped"}}
				return true
			}); err != nil {
				t.Fatal(err)
			}
			other.inv.Complete = mode != "unrelated incomplete"
			other.active = true
			inv, err := m.Inventory()
			if err != nil {
				t.Fatal(err)
			}
			rows, err := EditLocationHistoryWithScopes(inv.Scope, inv.MemberScopes(), nil)
			if err != nil {
				t.Fatal(err)
			}
			if mode == "unrelated offline" {
				other.active = false
			}
			if mode == "changed socket" {
				inv.memberScopes["rex"] = "rex:old-socket"
			}
			plan, err := PlanClosedLaunch(&inv, rows, wrapCompositeLocation("rex", saved))
			if err != nil {
				t.Fatal(err)
			}
			err = plan.WithDestination(m, config.Config{}, "review", func(parent Location) error {
				if mode == "race" {
					if err := os.WriteFile(filepath.Join(root, "race"), nil, 0600); err != nil {
						t.Fatal(err)
					}
				}
				loc, block, err := m.PlaceAgentPane(parent, AgentPlacement{Command: "new-fixture", Title: "review", ExactTitle: true, CreateOnly: true})
				if err == nil && (loc.Instance != "rex::rex:server" || !loc.IsTarget() || loc.WindowID == saved.WindowID || !strings.HasPrefix(block, "rex::block:")) {
					t.Fatalf("wrong owner: %+v, %q", loc, block)
				}
				return err
			})
			data, readErr := os.ReadFile(log)
			if mode == "race" || mode == "changed socket" {
				if err == nil || !os.IsNotExist(readErr) {
					t.Fatalf("launched despite changed destination: %v, %s", err, data)
				}
				return
			}
			want := "session.new_window"
			if mode == "missing" {
				want = "session.create"
			}
			got := string(data)
			if err != nil || readErr != nil || !strings.HasPrefix(got, want+"\n") || strings.Contains(got, saved.SessionID) != (mode != "missing") || strings.Contains(got, saved.WindowID) || !strings.Contains(got, `"window_label":"review"`) || strings.Count(got, "new-fixture") != 1 {
				t.Fatalf("wrong Rex command: %v, %v, %s", err, readErr, got)
			}
		})
	}
}

func TestClosedLaunchTmuxPlacement(t *testing.T) {
	clearMuxHost(t)
	installFakeTmux(t)
	for _, tc := range []struct {
		survives bool
		command  string
	}{
		{false, "new-fixture"}, {true, "new-fixture"}, {false, ""}, {true, ""},
	} {
		root := t.TempDir()
		t.Setenv("XDG_STATE_HOME", root)
		t.Setenv("TMUX", filepath.Join(root, "sock")+",101,1")
		log := filepath.Join(root, "log")
		t.Setenv("TMUX_FAKE_LOG", log)
		parent := Location{Instance: "101:100", Session: "work"}
		pane, want := "@88", "new-session -d -s work -n review"
		windows := "101:100\t$1\tother\t@2\treview\n"
		if tc.survives {
			parent.SessionID = "$3"
			pane, want = "@123", "new-window -d -t $3: -n review"
			windows += "101:100\t$3\twork\t@7\tshell\n"
		}
		t.Setenv("TMUX_FAKE_WINDOWS", windows)
		t.Setenv("TMUX_FAKE_PANES", pane+"\t101:100\t$3\twork\t@9\treview\n")
		req := AgentPlacement{Command: tc.command, Title: "review", ExactTitle: true, CreateOnly: true}
		loc, err := (tmux{}).PlaceAgent(parent, req)
		got, readErr := os.ReadFile(log)
		if err != nil || readErr != nil || loc.WindowID != "@9" || loc.Window != "review" || !strings.Contains(string(got), want) || strings.Contains(string(got), "split-window") || strings.Contains(string(got), "/bin/sh -c") != (tc.command != "") {
			t.Fatalf("tmux launch: %+v, %v, %v, %s", loc, err, readErr, got)
		}
		// A native creator wins after the picker validated the parent.
		t.Setenv("TMUX_FAKE_WINDOWS", windows+"101:100\t$3\twork\t@8\treview\n")
		if _, err := (tmux{}).PlaceAgent(parent, req); err != errClosedChanged {
			t.Fatalf("allowed collision: %+v, %v", tc, err)
		}
		if calls := readFile(t, log); strings.Count(calls, want) != 1 {
			t.Fatalf("duplicate creation: %s", calls)
		}
	}
}
