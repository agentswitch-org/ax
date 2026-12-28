package app

import (
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/service"
	"github.com/agentswitch-org/ax/internal/session"
)

func TestSeedProjectLabelFromOrigin(t *testing.T) {
	dir := t.TempDir()
	initGitRepo(t, dir)
	if out, err := exec.Command("git", "-C", dir, "remote", "add", "origin", "git@github.com:acme/widgets.git").CombinedOutput(); err != nil {
		t.Fatalf("git remote add: %v: %s", err, out)
	}

	if got := service.MuxGroup("project", nil, dir); got != "widgets" {
		t.Fatalf("project = %q, want widgets", got)
	}
}

func TestSeedProjectLabelFromToplevel(t *testing.T) {
	dir := t.TempDir()
	initGitRepo(t, dir)

	if got := service.MuxGroup("project", nil, dir); got != filepath.Base(dir) {
		t.Fatalf("project = %q, want %q (toplevel base name)", got, filepath.Base(dir))
	}
}

func TestSeedProjectLabelNotGitRepo(t *testing.T) {
	dir := t.TempDir()

	if got := service.MuxGroup("project", nil, dir); got != filepath.Base(dir) {
		t.Fatalf("project = %q, want %q (dir base name)", got, filepath.Base(dir))
	}
}

func TestSeedProjectLabelDoesNotOverride(t *testing.T) {
	dir := t.TempDir()
	initGitRepo(t, dir)
	if out, err := exec.Command("git", "-C", dir, "remote", "add", "origin", "git@github.com:acme/widgets.git").CombinedOutput(); err != nil {
		t.Fatalf("git remote add: %v: %s", err, out)
	}

	labels := []string{"project=blog"}
	if got := service.MuxGroup("project", labels, dir); got != "blog" || labels[0] != "project=blog" {
		t.Fatalf("project label overridden: %q, %v", got, labels)
	}
}

func TestMuxTargetFor(t *testing.T) {
	labels := []string{"project=agentswitch", "workstream=picker", "off=disabled"}
	for key, want := range map[string]string{"off": "", "": "", "project": "agentswitch", "workstream": "picker", "other": ""} {
		if got := service.MuxGroup(key, labels, ""); got != want {
			t.Errorf("mux_group=%q: target = %q, want %q", key, got, want)
		}
	}
	for _, missing := range [][]string{nil, {"role=worker"}} {
		if got := service.MuxGroup("project", missing, ""); got != "" {
			t.Errorf("missing project in %v: got %q", missing, got)
		}
	}
}

type callerWindowMux struct {
	recordingWindowMux
	members  []string
	restored []mux.Location
}

func (m *callerWindowMux) ActiveMembers() []string { return m.members }

func (m *callerWindowMux) RestoreWindow(dst mux.Location, _ mux.AgentPlacement, _ bool) error {
	m.restored = append(m.restored, dst)
	return nil
}

func TestForegroundNewAndEnterUseRexGroup(t *testing.T) {
	home := isolate(t)
	for _, key := range []string{"TMUX", "ZELLIJ", "HC_TERMINAL_ID", "HERDR_SOCKET_PATH", "HERDR_PANE_ID", "HERDR_ACTIVE_PANE_ID"} {
		t.Setenv(key, "")
	}
	t.Setenv("TERM_PROGRAM", "rex")
	t.Setenv("REX_BLOCK", "block:10000000-0000-4000-8000-000000000001")
	if mux.DetectedName() != "rex" {
		t.Skip("native caller detection unavailable")
	}
	writeAppCfg(t, "auto_stores=false\nmuxes=['tern','rex']\nmux_group='project'\n")
	cfg := loadConfig()
	m := &callerWindowMux{members: cfg.Muxes}
	a := App{mux: m, find: scriptedFinder{dir: home}, dirs: staticDirs{home}}
	if err := a.newLocalSession("claude", false, nil, sessionDestination{}); err != nil {
		t.Fatal(err)
	}
	if len(m.opens) != 1 || m.opens[0].target != "rex::"+filepath.Base(home) || !m.opens[0].focus {
		t.Fatalf("New: %+v", m.opens)
	}
	row := session.Session{Details: session.Details{ID: "11111111-2222-4333-8444-555555555555", Harness: "claude", Dir: home, Labels: []string{"project=review"}}}
	choice := nomuxChoice(row)
	choice.Config = cfg
	for _, tc := range []struct {
		background bool
		members    []string
		want       string
	}{
		// Single foreground Enter defaults to the calling container, not mux_group.
		{false, cfg.Muxes, "rex::"},
		// Background open preserves mux_group placement.
		{true, cfg.Muxes, "review"},
		// Without the caller in active members, single foreground Enter still avoids arbitrary mux_group.
		{false, []string{"tern"}, ""},
	} {
		m.members, m.opens = tc.members, nil
		if n, err := a.openSelection(choice, tc.background); err != nil || n != 1 || len(m.opens) != 1 || m.opens[0].target != tc.want || m.opens[0].focus == tc.background {
			t.Fatalf("Enter %+v: %v, %v, %+v", tc, n, err, m.opens)
		}
	}

	// Batch (multi-select) foreground preserves mux_group placement.
	row2 := session.Session{Details: session.Details{ID: "22222222-2222-4333-8444-555555555555", Harness: "claude", Dir: home, Labels: []string{"project=review"}}}
	batchChoice := nomuxChoice(row, row2)
	batchChoice.Config = cfg
	m.members, m.opens = cfg.Muxes, nil
	if n, err := a.openSelection(batchChoice, false); err != nil || n != 2 || len(m.opens) != 2 || m.opens[0].target != "review" || m.opens[1].target != "review" {
		t.Fatalf("batch Enter: n=%d err=%v opens=%+v", n, err, m.opens)
	}

	// Explicit native destination (ResumeLocations) still routes to RestoreWindow.
	dst := mux.Location{Instance: "tern::1", SessionID: "s1", WindowID: "w9", Window: "Saved"}
	explicit := nomuxChoice(row)
	explicit.Config = cfg
	explicit.ResumeLocations = map[string]mux.Location{row.ID: dst}
	m.members, m.opens, m.restored = cfg.Muxes, nil, nil
	if n, err := a.openSelection(explicit, false); err != nil || n != 1 || len(m.opens) != 0 || len(m.restored) != 1 || m.restored[0] != dst {
		t.Fatalf("explicit destination: n=%d err=%v opens=%+v restored=%+v", n, err, m.opens, m.restored)
	}
}

func TestYoloOverrideUsesConfiguredSkipPermissions(t *testing.T) {
	harnesses := append(config.Default().Harnesses,
		config.Harness{Name: "custom", Args: "--existing", SkipPermissions: "--trust-fixture"},
		config.Harness{Name: "claude", Format: "claude"},
		config.Harness{Name: "codex", Format: "codex"},
		config.Harness{Name: "pi", Format: "pi"},
	)
	for _, h := range harnesses {
		empty := ""
		captureStderr(t, func() {
			if got := *yoloOverride(h, &empty); got != h.SkipPermissions {
				t.Fatalf("%s: relaunch flags = %q, want configured %q", h.Name, got, h.SkipPermissions)
			}
		})
	}
}

func initGitRepo(t *testing.T, dir string) {
	t.Helper()
	if out, err := exec.Command("git", "-C", dir, "init").CombinedOutput(); err != nil {
		t.Fatalf("git init: %v: %s", err, out)
	}
}
