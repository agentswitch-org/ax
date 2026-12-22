//go:build !windows

package mux

import (
	"fmt"
	"os"
	"strings"
	"testing"
)

func TestTernOMPJournalTarget(t *testing.T) {
	isolatedTern(t)
	pid := os.Getpid()
	script := strings.Replace(ternFixture, `{"clients":`, `{"panes":[%s],"clients":`, 1)
	script = strings.Replace(script, `if [ "$1" = inspect ]; then`, "if [ \"$1\" = inspect ]; then\n  echo inspect >> \"$HOME/inspections\"", 1)
	script = strings.Replace(script, `"$FIXTURE_WINDOWS"`, `"$REPORT" "$FIXTURE_WINDOWS"`, 1)
	script = strings.Replace(script, `printf '{"pane":%s,"group":%s}\n' "$5" "$pid"`, `
  [ "$3" = "$EXPECT_WINDOW" ] && [ "$5" = 3 ] || exit 1
  printf '{"pane":3,"group":%s,"foreground":{"pid":%s}}\n' "$GROUP" "$FOREGROUND"`, 1)
	if err := os.WriteFile(ternExecutable(), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	const valid = `{"pane":3,"working":true,"omp_session_file":"/record.jsonl"}`
	t.Setenv("REPORT", valid)
	t.Setenv("GROUP", fmt.Sprint(pid))
	t.Setenv("FOREGROUND", fmt.Sprint(pid))
	backend := &probedTern{}
	m := newCompositeMembers([]compositeMember{{name: "tern", backend: backend}})
	for _, window := range []string{"", "2"} {
		t.Setenv("EXPECT_WINDOW", window)
		w := ternMux{socket: os.Getenv("FIXTURE_SOCKET"), window: window}
		inst, err := w.instance()
		if err != nil {
			t.Fatal(err)
		}
		p := wrapCompositePane("tern", Pane{ID: inst + "-3", PID: pid, Agent: "omp", Cmd: "omp", Location: Location{Instance: inst, SessionID: "1", WindowID: "2"}})
		if got, ok := TernOMPJournal(t.Context(), m, p); !ok || !got.Working || got.Path != "/record.jsonl" {
			t.Fatalf("lost exact window %q: %+v", window, got)
		}
		if window != "" {
			continue
		}
		if got, err := os.ReadFile(os.Getenv("HOME") + "/inspections"); err != nil || string(got) != "inspect\n" {
			t.Fatalf("expected a single inspection for both window and journal: %q, %v", got, err)
		}
		m.sessionOwner["other"] = "tmux"
		for _, file := range []string{"", "/record.jsonl", "/unrelated.jsonl"} {
			inv := TernOMPReadInventory(t.Context(), m, file)
			if inv == nil || inv.Complete || m.sessionOwner["other"] != "tmux" {
				t.Fatal("partial inventory changed action ownership")
			}
			if file == "/unrelated.jsonl" {
				if len(inv.Panes) != 0 {
					t.Fatal("unrelated journal selected a block")
				}
			} else if inv.Scope != "composite:tern" || len(inv.Panes) != 2 || inv.Panes[1].ID != p.ID || inv.Panes[1].PID != pid {
				t.Fatalf("lost exact composite namespace: %+v", inv.Panes)
			}
		}
		for name, change := range map[string]func(*Pane){
			"wrong backend": func(p *Pane) { p.ID = "tmux::" + inst + "-3" },
			"wrong block":   func(p *Pane) { p.ID = "tern::" + inst + "-4" },
			"other parent":  func(p *Pane) { p.Location.SessionID = "4" },
			"moved tab":     func(p *Pane) { p.Location.WindowID = "5" },
			"old daemon":    func(p *Pane) { p.Location.Instance += "old" },
			"already bound": func(p *Pane) { p.SessionVerified = true },
			"shell":         func(p *Pane) { p.Cmd = "zsh" },
			"tag only":      func(p *Pane) { p.Agent, p.Tag = "", "omp" },
		} {
			t.Run(name, func(t *testing.T) {
				bad := p
				change(&bad)
				if _, ok := TernOMPJournal(t.Context(), m, bad); ok {
					t.Fatal("accepted stale Target")
				}
			})
		}
		for _, report := range []string{valid + "," + valid, strings.Replace(valid, ":3", ":4", 1), `{"pane":3,"omp_session_file":"relative.jsonl"}`, `{"pane":3,"hibernated":true,"omp_session_file":"/x.jsonl"}`, `{"pane":3,"title":"/record.jsonl"}`} {
			t.Setenv("REPORT", report)
			if _, ok := TernOMPJournal(t.Context(), m, p); ok {
				t.Fatalf("accepted ambiguous or stale metadata: %s", report)
			}
		}
		t.Setenv("REPORT", valid)
		for _, key := range []string{"GROUP", "FOREGROUND"} {
			t.Setenv(key, "1")
			if _, ok := TernOMPJournal(t.Context(), m, p); ok {
				t.Fatalf("accepted changed %s", key)
			}
			t.Setenv(key, fmt.Sprint(pid))
		}
	}
}
