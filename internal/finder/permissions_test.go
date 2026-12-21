package finder

import (
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/keys"
	"github.com/agentswitch-org/ax/internal/live"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/state"
	"github.com/agentswitch-org/ax/internal/view"
)

func TestPermissionPicker(t *testing.T) {
	p := mousePicker(t, "stacked")
	p.Config.Harnesses = config.Default().Harnesses
	p.visual = -1
	p.Sessions[0].Harness = "grok"
	s := p.Sessions[0]
	key := session.Key(s)
	p.Meta = map[string]view.RowMeta{}
	action := p.km.Lookup("U")
	if action != keys.Permissions {
		t.Fatal(action)
	}
	// No screen input channel or confirm callback: the key itself is the action.
	for _, mode := range []string{"on", "off"} {
		if !p.dispatch(action) || len(p.choice.Picked) != 1 || p.choice.Picked[0].ID != s.ID || p.choice.Permissions != mode {
			t.Fatal(mode, p.choice)
		}
		p.choice = Choice{}
		p.Meta[key] = view.RowMeta{Runtime: state.Runtime{Yolo: true}}
	}
	p.Meta[key] = view.RowMeta{Runtime: state.Runtime{State: state.Live}}
	if p.dispatch(action) || p.notice == "" {
		t.Fatal("unowned live Session accepted")
	}
	p.Sessions[0].LivePane = "%11"
	for name, want := range map[string]string{"pi": "no built-in approval gate", "opencode": "ax hook install opencode", "codex": "conversation ID"} {
		p.Sessions[0].Harness = name
		if p.dispatch(action) || !strings.Contains(p.notice, want) {
			t.Fatal(name, p.notice)
		}
	}
}

func TestCodexNativePermissionPicker(t *testing.T) {
	p := mousePicker(t, "stacked")
	p.Config.Harnesses = config.Default().Harnesses
	p.visual = -1
	p.Sessions[0].Harness = "codex"
	s := p.Sessions[0]
	key := session.Key(s)
	var calls []string
	p.CodexPermissions = func(_ config.Harness, r session.Session, mode string) (bool, error) {
		if r.ID != s.ID {
			t.Fatal("redirected action", r)
		}
		calls = append(calls, mode)
		return true, nil
	}
	for _, want := range []bool{true, false} {
		if p.dispatch(keys.Permissions) || p.Meta[key].Yolo != want {
			t.Fatal("no in-place acknowledgement", want, p.notice)
		}
		m := p.Meta[key]
		m.Yolo = !want
		p.Meta[key] = m
		p.reconcileModes()
		if p.Meta[key].Yolo != want {
			t.Fatal("old snapshot reverted acknowledged change")
		}
	}
	if !slices.Equal(calls, []string{"on", "off"}) {
		t.Fatal(calls)
	}
	p.CodexPermissions = func(config.Harness, session.Session, string) (bool, error) { return false, errors.New("rejected") }
	p.dispatch(keys.Permissions)
	if p.Meta[key].Yolo || !strings.Contains(p.notice, "rejected") {
		t.Fatal("false success", p.notice)
	}
}

func TestCodexAcknowledgedModePersistsPastTTLUntilTranscriptUpdates(t *testing.T) {
	p := mousePicker(t, "stacked")
	p.Config.Harnesses = config.Default().Harnesses
	p.visual = -1
	p.Sessions[0].Harness = "codex"
	oldAt := time.Now().Add(-time.Minute)
	p.Sessions[0].BypassAt = oldAt
	s := p.Sessions[0]
	key := session.Key(s)
	p.CodexPermissions = func(config.Harness, session.Session, string) (bool, error) { return true, nil }
	p.dispatch(keys.Permissions)
	if !p.Meta[key].Yolo {
		t.Fatal("expected yolo=true after acknowledge")
	}
	// Simulate >8s passing with no new Codex turn written yet.
	c := p.modeChanges[key]
	c.until = time.Now().Add(-time.Second)
	p.modeChanges[key] = c
	p.Meta[key] = view.RowMeta{Runtime: state.Runtime{State: state.Live, Yolo: false}}
	p.reconcileModes()
	if !p.Meta[key].Yolo {
		t.Fatal("acknowledged Codex mode reverted before transcript updated")
	}
	// Once Codex records a newer BypassAt, transcript truth wins again.
	p.Sessions[0].BypassAt = oldAt.Add(time.Second)
	p.Meta[key] = view.RowMeta{Runtime: state.Runtime{State: state.Live, Yolo: false}}
	p.reconcileModes()
	if p.Meta[key].Yolo {
		t.Fatal("newer transcript setting should supersede acknowledged override")
	}
}

func TestDetachedPermissionErrorSurfacesInPickerNotice(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	p := mousePicker(t, "stacked")
	p.Config.Harnesses = config.Default().Harnesses
	s := p.Sessions[0]
	key := session.Key(s)
	p.Meta = map[string]view.RowMeta{key: {Runtime: state.Runtime{State: state.Live}}}
	p.rememberMode(s, true, false)
	live.WritePermissionError(s.ID, errors.New("previous process did not exit"))
	p.reconcileModes()
	if !strings.Contains(p.notice, "previous process did not exit") {
		t.Fatalf("expected detached error in picker notice, got %q", p.notice)
	}
	if _, ok := p.modeChanges[key]; ok {
		t.Fatal("pending modeChange should clear after surfacing error")
	}
	if p.Meta[key].YoloPending != "" {
		t.Fatalf("expected pending cleared after error, got %q", p.Meta[key].YoloPending)
	}
}

func TestPendingYoloBlinksThenFlashesInSessionsToolbar(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	p := mousePicker(t, "stacked")
	p.Config.Harnesses = config.Default().Harnesses
	s := p.Sessions[0]
	key := session.Key(s)
	p.Meta = map[string]view.RowMeta{key: {Runtime: state.Runtime{State: state.Live}}}
	p.rememberMode(s, true, false)
	if p.Meta[key].YoloPending != "on" || !p.hasPendingYolo() {
		t.Fatalf("expected pending YOLO state immediately: %+v", p.Meta[key])
	}
	p.Meta[key] = view.RowMeta{Runtime: state.Runtime{State: state.Live, Yolo: false, YoloPending: "on"}}
	p.reconcileModes()
	if p.Meta[key].YoloPending != "on" || p.flashText != "" {
		t.Fatalf("expected still blinking while server reports pending: meta=%+v flash=%q", p.Meta[key], p.flashText)
	}
	p.Meta[key] = view.RowMeta{Runtime: state.Runtime{State: state.Live, Yolo: true}}
	p.reconcileModes()
	if p.Meta[key].YoloPending != "" || p.hasPendingYolo() {
		t.Fatalf("expected pending cleared after activation: meta=%+v", p.Meta[key])
	}
	if !strings.Contains(view.StripANSI(p.flashText), "YOLO mode activated") {
		t.Fatalf("expected activation flash, got %q", view.StripANSI(p.flashText))
	}
	if bar := view.StripANSI(p.sessionsToolbarLine(120)); !strings.Contains(bar, "YOLO mode activated") {
		t.Fatalf("expected activation notification in sessions toolbar, got %q", bar)
	}
}
