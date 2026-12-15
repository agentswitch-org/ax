package finder

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/state"
	"github.com/agentswitch-org/ax/internal/view"
)

func TestCodexPickerSpinner(t *testing.T) {
	p := mousePicker(t, "stacked")
	p.Config.Columns = []string{"spin", "harness", "status"}
	now := time.Now()
	s := session.Session{Details: session.Details{ID: "thread", Harness: "codex"}, LivePane: "%1"}
	pane := mux.Pane{ID: "%1", AgentStatus: "idle", ScreenWorkingAt: now}
	check := func(want bool) {
		t.Helper()
		rows := []session.Session{s}
		inv := &mux.Inventory{LiveSessions: map[string]mux.Pane{s.ID: pane}}
		meta := BuildMeta(rows, map[string]string{s.ID: pane.ID}, nil, inv)
		p.applyReindex(HostUpdate{Config: p.Config, Sessions: rows, Meta: meta, Inventory: inv})
		p.frame = 0
		first := p.rowLine(0, 80)
		p.frame++
		second := p.rowLine(0, 80)
		if p.working != want || (first != second) != want || strings.Contains(first, "⠋") != want || strings.Contains(second, "⠙") != want {
			t.Fatalf("want spinner=%t, got %+v, frames %q and %q", want, meta[s.ID], first, second)
		}
	}
	check(true)
	pane.ScreenWorkingAt = time.Time{}
	check(false)
	s.LivePane = ""
	s.TurnState, s.TurnAt = "working", now.Add(-2*state.HookFresh)
	s.Last = now.Add(-time.Minute)
	check(true)
	s.Last = s.TurnAt
	check(false)
	pane.ScreenWorkingAt = now
	check(true)
	pane.ScreenInput = true
	check(false)
	pane.ScreenInput = false
	s.TurnState, s.TurnAt = "blocked", now.Add(-time.Second)
	check(false)
	s.TurnState, s.TurnAt = "stop", now.Add(time.Second)
	check(false)
}

// Reindex the same open picker, including the on-disk index cache. Settings,
// a pending tool question, answering it and a completed turn are distinct.
func TestPickerFollowsCodexEvents(t *testing.T) {
	p := mousePicker(t, "stacked")
	root := t.TempDir()
	file := filepath.Join(root, "thread.jsonl")
	cfg := p.Config
	cfg.Harnesses = []config.Harness{{Name: "codex", Format: "codex", Glob: config.StringList{file}, IDRe: `/(?P<id>thread)\.jsonl$`}}
	cfg.Columns = []string{"model", "status"}
	at := time.Now().Add(-time.Minute)
	p.openStamp = at.Add(-time.Minute).Unix()
	loc := mux.Location{SessionID: "s", WindowID: "w"}
	parent := locationRow{Location: mux.Location{SessionID: "s"}}
	target := locationRow{Location: loc}
	inv := &mux.Inventory{Scope: "tmux:fixture", Windows: map[string]mux.LocationRecord{loc.Key(): {Location: loc}}, LiveSessions: map[string]mux.Pane{"thread": {ID: "%1", Location: loc}}}
	step := func(kind, payload, model string, dot, blocked bool) {
		t.Helper()
		at = at.Add(time.Second)
		f, err := os.OpenFile(file, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
		if err != nil {
			t.Fatal(err)
		}
		_, err = fmt.Fprintf(f, `{"timestamp":%q,"type":%q,"payload":%s}`+"\n", at.UTC().Format(time.RFC3339Nano), kind, payload)
		if err != nil {
			t.Fatal(err)
		}
		f.Close()
		rows := session.Index(cfg)
		if len(rows) != 1 {
			t.Fatal(rows)
		}
		meta := BuildMeta(rows, map[string]string{"thread": "%1"}, nil, inv)
		p.applyReindex(HostUpdate{Config: cfg, Sessions: rows, Meta: meta, Inventory: inv})
		p.chooseLocation(target)
		line := p.rowLine(p.cursor, 120)
		if p.Sessions[0].Model != model || (model != "" && !strings.Contains(line, model)) || (meta["thread"].Waiting == "input") != blocked || strings.Contains(line, "●") != dot || (p.locations.activityDot(target) != "") != dot || (p.locations.activityDot(parent) != "") != dot {
			t.Fatalf("after %s: model=%q, meta=%+v, row=%s, parent=%q", payload, p.Sessions[0].Model, meta["thread"], line, p.locations.activityDot(parent))
		}
	}
	step("session_meta", `{"id":"thread"}`, "", false, false)
	step("turn_context", `{"model":"old"}`, "old", false, false)
	step("event_msg", `{"type":"thread_settings_applied","thread_id":"another","thread_settings":{"model":"wrong"}}`, "old", false, false)
	step("event_msg", `{"type":"thread_settings_applied","thread_id":"thread","thread_settings":{"model":"new"}}`, "new", false, false)
	step("event_msg", `{"type":"task_started"}`, "new", false, false)
	step("response_item", `{"type":"function_call","call_id":"q","name":"request_user_input"}`, "new", true, true)
	step("response_item", `{"type":"function_call_output","call_id":"unrelated"}`, "new", true, true)
	step("response_item", `{"type":"function_call_output","call_id":"q"}`, "new", false, false)
	step("event_msg", `{"type":"task_complete"}`, "new", true, false)
	step("event_msg", `{"type":"thread_settings_applied","thread_settings":{"model":"next"}}`, "next", true, false)
	step("event_msg", `{"type":"task_started"}`, "next", false, false)
}

func TestGrokPermissionRequestAcknowledgementAndResolution(t *testing.T) {
	p := mousePicker(t, "stacked")
	base := time.Now().UTC().Add(-20 * time.Minute)
	p.openStamp = base.Unix()
	const id = "11111111-2222-4333-8444-555555555555"
	dir := filepath.Join(t.TempDir(), id)
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	f, err := os.Create(filepath.Join(dir, "events.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	// The ACP stream is quiet during the wait, or another parallel tool keeps
	// streaming. Neither should hide an outstanding native permission request.
	s := session.Session{Details: session.Details{ID: id, Harness: "grok"}, File: filepath.Join(dir, "updates.jsonl"), TurnState: "working", TurnAt: base.Add(4 * time.Second)}
	dst := mux.Location{SessionID: "$1", WindowID: "@2"}
	inv := &mux.Inventory{Scope: "tmux:fixture", Windows: map[string]mux.LocationRecord{dst.Key(): {Location: dst}}, LiveSessions: map[string]mux.Pane{id: {Location: dst, ID: "%3", AgentStatus: "working"}}}
	parent := mux.Location{SessionID: dst.SessionID}
	emit := func(n int, kind, tool string) {
		t.Helper()
		_, err := fmt.Fprintf(f, `{"type":%q,"ts":%q,"tool_name":%q}`+"\n", kind, base.Add(time.Duration(n)*time.Second).Format(time.RFC3339Nano), tool)
		if err != nil {
			t.Fatal(err)
		}
	}
	check := func(wait, dot bool) {
		t.Helper()
		rows := []session.Session{s}
		meta := BuildMeta(rows, map[string]string{id: "%3"}, nil, inv)
		p.applyReindex(HostUpdate{Config: p.Config, Sessions: rows, Meta: meta, Inventory: inv})
		p.chooseLocation(locationRow{Location: dst})
		if (meta[id].Waiting == "input") != wait || strings.Contains(p.rowLine(p.cursor, 120), "●") != dot || (p.locations.activity[dst.Key()] == locationNeedsInput) != dot || (p.locations.activity[parent.Key()] == locationNeedsInput) != dot {
			t.Fatalf("waiting=%v dot=%v: meta=%+v unread=%v activity=%v", wait, dot, meta[id], p.unread, p.locations.activity)
		}
	}
	emit(1, "permission_requested", "edit")
	check(true, true)
	emit(2, "permission_requested", "read")
	emit(2, "permission_resolved", "read")
	check(true, true)
	s.LastOpened = base.Add(10 * time.Minute)
	check(true, false) // visit, not approval
	emit(658, "permission_resolved", "edit")
	check(false, false)
	emit(659, "permission_requested", "edit")
	check(true, true) // same tool, new request
	emit(660, "permission_resolved", "edit")
	check(false, false)
	emit(661, "permission_requested", "read")
	emit(661, "permission_resolved", "read")
	check(false, false) // automatic grant
}

func TestVisitClearsDotWithoutAnsweringApproval(t *testing.T) {
	p := mousePicker(t, "stacked")
	p.Config.Columns = []string{"spin", "status"}
	p.openStamp = time.Now().Unix()
	for _, host := range []string{"", "lab"} {
		s := session.Session{Host: host, Details: session.Details{ID: "id", Harness: "codex"}, LastOpened: time.Now().Add(-time.Second)}
		key := session.Key(s)
		loc := mux.Location{SessionID: "s", WindowID: "w"}
		inv := &mux.Inventory{Scope: "tmux:fixture", Windows: map[string]mux.LocationRecord{loc.Key(): {Location: loc}}, LiveSessions: map[string]mux.Pane{key: {ID: "%1", Location: loc, ScreenInput: true}}}
		rows := []session.Session{s}
		meta := BuildMeta(rows, map[string]string{key: "%1"}, map[string]state.Runtime{key: {State: state.Live}}, inv)
		p.applyReindex(HostUpdate{Config: p.Config, Sessions: rows, Meta: meta, Inventory: inv})
		p.chooseLocation(locationRow{Location: loc})
		line := p.rowLine(p.cursor, 80)
		if !strings.HasPrefix(view.StripANSI(line), "› ● needs you") || !strings.Contains(line, view.ANSI("1;31", "●")) || p.locations.activity[loc.Key()] != locationNeedsInput {
			t.Fatalf("new approval not marked: %q", line)
		}
		rows[0].LastOpened = time.Now().Add(time.Second)
		p.screenWait = loadPrefs().ScreenWait
		p.applyReindex(HostUpdate{Config: p.Config, Sessions: rows, Meta: meta, Inventory: inv})
		line = view.StripANSI(p.rowLine(p.cursor, 80))
		if !p.unread[key].IsZero() || strings.Contains(line, "●") || !strings.HasPrefix(line, "›   needs you") || p.locations.activity[loc.Key()] != 0 || meta[key].Waiting != "input" {
			t.Fatalf("visit should acknowledge the circle but not answer the prompt: %q, %+v", line, meta)
		}
		delete(inv.LiveSessions, key)
		meta = BuildMeta(rows, nil, nil, inv)
		p.applyReindex(HostUpdate{Config: p.Config, Sessions: rows, Meta: meta, Inventory: inv})
		if p.locations.activity[loc.Key()] != 0 || p.attention != 0 {
			t.Fatal("stale approval after pane disappeared")
		}
		if !p.screenWait[key].IsZero() {
			t.Fatal("later approval would be mistaken for the old one")
		}
	}
}
