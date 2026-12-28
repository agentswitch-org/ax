package mux

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/agentswitch-org/ax/internal/axdir"
	"github.com/agentswitch-org/ax/internal/config"
)

type stubCompositeMux struct {
	mu           sync.Mutex
	active       bool
	hasWindows   bool
	inv          Inventory
	invErr       error
	focused      []string
	focusedLocs  []Location
	sent         []string
	interrupted  []string
	closed       []string
	opened       []string
	created      []string
	changed      []string
	screenByPane map[string]string
}

func (s *stubCompositeMux) Active() bool     { return s.active }
func (s *stubCompositeMux) HasWindows() bool { return s.hasWindows }
func (s *stubCompositeMux) Panes() []Pane    { return s.inv.Panes }
func (s *stubCompositeMux) Inventory() (Inventory, error) {
	if s.invErr != nil {
		return Inventory{}, s.invErr
	}
	return s.inv, nil
}
func (s *stubCompositeMux) Open(dir, title, cmd, sessionID, target string, focus bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.opened = append(s.opened, target+"|"+title+"|"+cmd)
	return nil
}
func (s *stubCompositeMux) Focus(window string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.focused = append(s.focused, window)
	return nil
}
func (s *stubCompositeMux) FocusLocation(loc Location) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.focusedLocs = append(s.focusedLocs, loc)
	return "focused-" + loc.WindowID, nil
}
func (s *stubCompositeMux) NewPane(loc Location, cmd string) error { return nil }
func (s *stubCompositeMux) Send(sessionID, text string, enter bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sent = append(s.sent, sessionID+":"+text)
	return nil
}
func (s *stubCompositeMux) Interrupt(sessionID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.interrupted = append(s.interrupted, sessionID)
	return nil
}
func (s *stubCompositeMux) PaneTail(sessionID string, lines int) string {
	return "tail:" + sessionID
}
func (s *stubCompositeMux) MoveWindow(sessionID, target string) error { return nil }
func (s *stubCompositeMux) CloseWindow(sessionID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed = append(s.closed, sessionID)
	return nil
}
func (s *stubCompositeMux) ReadScreen(target string) (string, error) {
	if out, ok := s.screenByPane[target]; ok {
		return out, nil
	}
	return "screen:" + target, nil
}
func (s *stubCompositeMux) PlaceAgent(dst Location, req AgentPlacement) (Location, error) {
	return Location{
		Instance:  dst.Instance,
		SessionID: dst.SessionID,
		Session:   dst.Session,
		WindowID:  "placed-" + req.Title,
		Window:    req.Title,
	}, nil
}
func (s *stubCompositeMux) RestoreWindow(saved Location, req AgentPlacement, focus bool) error {
	return nil
}
func (s *stubCompositeMux) createLocation(parent Location, name string) (Location, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.created = append(s.created, parent.SessionID+":"+name)
	return Location{
		Instance:  parent.Instance,
		SessionID: parent.SessionID,
		Session:   parent.Session,
		WindowID:  "w-" + name,
		Window:    name,
	}, nil
}
func (s *stubCompositeMux) changeLocation(loc Location, verb, value string, dest Location) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.changed = append(s.changed, verb+":"+loc.WindowID+"->"+value)
	return nil
}

func TestCallerTargetPreservesNativeAndExplicitOwners(t *testing.T) {
	clearMuxHost(t)
	t.Setenv("TERM_PROGRAM", "rex")
	t.Setenv("REX_BLOCK", "block:12345678-1234-4321-9876-000000000001")
	if DetectedName() != "rex" {
		t.Skip("native caller detection unavailable")
	}
	tm := &stubCompositeMux{active: true, hasWindows: true}
	rx := &stubCompositeMux{active: true, hasWindows: true}
	c := newCompositeMembers([]compositeMember{{"tmux", tm}, {"rex", rx}})
	cfg := config.Config{Muxes: []string{"tmux", "rex"}}
	const native = "window:12345678-1234-4321-9876-000000000002"
	for _, group := range []string{"review", "tmux::work", native} {
		if err := c.Open("", "title", "run", "", CallerTarget(c, cfg, group), true); err != nil {
			t.Fatal(err)
		}
	}
	if !slices.Equal(rx.opened, []string{"review|title|run", native + "|title|run"}) || !slices.Equal(tm.opened, []string{"work|title|run"}) {
		t.Fatalf("wrong member: Rex=%v tmux=%v", rx.opened, tm.opened)
	}
	rx.active = false
	if got := CallerTarget(c, cfg, "review"); got != "review" {
		t.Fatalf("inactive caller forced %q", got)
	}
	c = newCompositeMembers([]compositeMember{{"tmux", tm}, {"tern", tm}})
	if got := CallerTarget(c, config.Config{Muxes: []string{"tmux", "tern"}}, ""); got != "" {
		t.Fatalf("unconfigured caller forced %q", got)
	}
}

func TestRexCompositeNativeSelectors(t *testing.T) {
	const block = "block:12345678-1234-4321-9876-000000000001"
	const window = "window:12345678-1234-4321-9876-000000000002"
	const parent = "session:12345678-1234-4321-9876-000000000003"
	tm := &stubCompositeMux{active: true, hasWindows: true}
	rx := &stubCompositeMux{active: true, hasWindows: true}
	c := newCompositeMembers([]compositeMember{{"tmux", tm}, {"rex", rx}})
	for _, selector := range []string{block, "rex::" + block} {
		if err := c.Focus(selector); err != nil {
			t.Fatal(err)
		}
		if got, err := c.ReadScreen(selector); err != nil || got != "screen:"+block || c.PaneTail(selector, 10) != "tail:"+block {
			t.Fatalf("read %s: %q, %v", selector, got, err)
		}
		if !IsRawPaneTarget("box/"+selector) || !isNativePaneID("box/"+selector) {
			t.Fatalf("host qualification hid a block: %s", selector)
		}
	}
	for _, target := range []string{parent, "rex::" + window} {
		if err := c.Open("", "title", "run", "", target, false); err != nil {
			t.Fatal(err)
		}
		if _, err := ResolveLaunchTarget(tm, config.Config{Mux: "tmux"}, target); err == nil {
			t.Fatalf("accepted Rex target %q on tmux", target)
		}
	}
	if !slices.Equal(rx.focused, []string{block, block}) || !slices.Equal(rx.opened, []string{parent + "|title|run", window + "|title|run"}) || len(tm.focused)+len(tm.opened) != 0 {
		t.Fatalf("wrong owner: %+v, %+v", rx, tm)
	}
	if _, _, err := c.PlaceAgentPane(Location{Instance: "tmux::socket"}, AgentPlacement{Pane: block}); err == nil {
		t.Fatal("accepted a raw Rex move source on tmux")
	}
	rx.active = false
	if c.Focus(block) == nil || c.Open("", "", "run", "", parent, false) == nil || len(tm.focused)+len(tm.opened) != 0 {
		t.Fatal("inactive Rex fell through to tmux")
	}
}

func TestCompositeMuxAggregatesAndRoutes(t *testing.T) {
	locA := Location{Instance: "srv1", SessionID: "$1", Session: "dev", WindowID: "@1", Window: "api"}
	locB := Location{Instance: "gui0", SessionID: "ws-1", Session: "desktop", WindowID: "win-42", Window: "Browser"}

	muxA := &stubCompositeMux{
		active:     true,
		hasWindows: true,
		inv: Inventory{
			Complete:   true,
			Scope:      "tmux:srv1",
			Origin:     locA,
			OriginPane: "%1",
			Windows: map[string]LocationRecord{
				locA.Key(): {Location: locA, Agents: []string{"sess-a"}},
			},
			Panes: []Pane{{
				Location:  locA,
				ID:        "%1",
				Window:    "@1",
				Locator:   "dev:1.0",
				SessionID: "sess-a",
				Cmd:       "claude",
			}},
		},
		screenByPane: map[string]string{"%1": "tmux output"},
	}

	muxB := &stubCompositeMux{
		active:     true,
		hasWindows: true,
		inv: Inventory{
			Complete: true,
			Scope:    "desktop:gui0",
			Windows: map[string]LocationRecord{
				locB.Key(): {Location: locB, Agents: []string{"sess-b"}},
			},
			Panes: []Pane{{
				Location:  locB,
				ID:        "win-42",
				Window:    "win-42",
				Locator:   "ws-1/win-42",
				SessionID: "sess-b",
				Cmd:       "codex",
			}},
		},
		screenByPane: map[string]string{"win-42": "desktop output"},
	}

	muxInactive := &stubCompositeMux{active: false, hasWindows: true}

	comp := newCompositeMembers([]compositeMember{
		{name: "tmux", backend: muxA},
		{name: "desktop", backend: muxB},
		{name: "wezterm", backend: muxInactive},
	})

	if !comp.Active() || !comp.HasWindows() {
		t.Fatalf("expected active composite mux with windows")
	}
	for dst, want := range map[string]string{"dev": "tmux", "tmux::srv1": "tmux", "desktop::gui0": "desktop"} {
		if got := LaunchBackendName(comp, config.Config{}, dst); got != want {
			t.Fatalf("launch backend for %q = %q, want %q", dst, got, want)
		}
	}

	inv, err := comp.Inventory()
	if err != nil {
		t.Fatalf("Inventory error: %v", err)
	}
	if !inv.Complete {
		t.Fatalf("expected Complete=true when all active backends are complete")
	}
	// Scope stays stable across configured backends even when one is offline.
	if inv.Scope != "composite:tmux+desktop+wezterm" {
		t.Fatalf("unexpected scope: %q", inv.Scope)
	}
	if inv.OriginPane != "tmux::%1" {
		t.Fatalf("unexpected OriginPane: %q", inv.OriginPane)
	}
	if len(inv.Panes) != 2 || len(inv.Windows) != 2 {
		t.Fatalf("expected 2 panes and 2 windows, got %d panes / %d windows", len(inv.Panes), len(inv.Windows))
	}

	// Verify namespaced targets and locators.
	byID := map[string]Pane{}
	for _, p := range inv.Panes {
		byID[p.SessionID] = p
	}
	if byID["sess-a"].Target() != "tmux::%1" || byID["sess-a"].Locator != "tmux:dev:1.0" {
		t.Fatalf("unexpected pane A: %+v", byID["sess-a"])
	}
	if byID["sess-b"].Target() != "desktop::win-42" || byID["sess-b"].Locator != "desktop:ws-1/win-42" {
		t.Fatalf("unexpected pane B: %+v", byID["sess-b"])
	}
	if _, err := comp.PlaceAgent(byID["sess-b"].Location, AgentPlacement{Pane: byID["sess-a"].ID, Agent: "sess-a"}); err == nil {
		t.Fatalf("expected cross-backend live pane move to fail")
	}

	// Focus routes via :: target AND via : locator.
	if err := comp.Focus("desktop::win-42"); err != nil {
		t.Fatalf("Focus desktop target: %v", err)
	}
	if err := comp.Focus("tmux:dev:1.0"); err != nil {
		t.Fatalf("Focus tmux locator: %v", err)
	}
	if len(muxB.focused) != 1 || muxB.focused[0] != "win-42" {
		t.Fatalf("expected desktop focused [win-42], got %v", muxB.focused)
	}
	if len(muxA.focused) != 1 || muxA.focused[0] != "dev:1.0" {
		t.Fatalf("expected tmux focused [dev:1.0], got %v", muxA.focused)
	}

	// FocusLocation unwraps instance and wraps returned pane ID.
	paneID, err := comp.FocusLocation(byID["sess-b"].Location)
	if err != nil {
		t.Fatalf("FocusLocation: %v", err)
	}
	if paneID != "desktop::focused-win-42" {
		t.Fatalf("unexpected FocusLocation paneID: %q", paneID)
	}
	if len(muxB.focusedLocs) != 1 || muxB.focusedLocs[0].Instance != "gui0" {
		t.Fatalf("expected unwrapped instance gui0, got %+v", muxB.focusedLocs)
	}

	// ReadScreen routes to owning backend.
	out, err := comp.ReadScreen("desktop::win-42")
	if err != nil || out != "desktop output" {
		t.Fatalf("ReadScreen desktop = %q, %v", out, err)
	}
	out, err = comp.ReadScreen("tmux::%1")
	if err != nil || out != "tmux output" {
		t.Fatalf("ReadScreen tmux = %q, %v", out, err)
	}

	// Send / Interrupt / PaneTail / CloseWindow route by owning session.
	if err := comp.Send("sess-b", "hello", true); err != nil {
		t.Fatalf("Send sess-b: %v", err)
	}
	if err := comp.Interrupt("sess-a"); err != nil {
		t.Fatalf("Interrupt sess-a: %v", err)
	}
	if tail := comp.PaneTail("sess-b", 10); tail != "tail:sess-b" {
		t.Fatalf("unexpected PaneTail: %q", tail)
	}
	if err := comp.CloseWindow("sess-b"); err != nil {
		t.Fatalf("CloseWindow sess-b: %v", err)
	}
	if len(muxB.sent) != 1 || muxB.sent[0] != "sess-b:hello" {
		t.Fatalf("unexpected desktop sent: %v", muxB.sent)
	}
	if len(muxA.interrupted) != 1 || muxA.interrupted[0] != "sess-a" {
		t.Fatalf("unexpected tmux interrupted: %v", muxA.interrupted)
	}
	if len(muxB.closed) != 1 || muxB.closed[0] != "sess-b" {
		t.Fatalf("unexpected desktop closed: %v", muxB.closed)
	}

	if err := comp.CloseWindow("tmux::%1"); err != nil || !slices.Equal(muxA.closed, []string{"%1"}) {
		t.Fatal(err, muxA.closed)
	}

	// Open routes explicit owner::target to desktop, unprefixed to primary (tmux).
	if err := comp.Open("/tmp", "t1", "claude", "s1", "desktop::ws-1", true); err != nil {
		t.Fatalf("Open desktop: %v", err)
	}
	if err := comp.Open("/tmp", "t2", "codex", "s2", "dev", true); err != nil {
		t.Fatalf("Open primary: %v", err)
	}
	if len(muxB.opened) != 1 || !strings.HasPrefix(muxB.opened[0], "ws-1|t1|") {
		t.Fatalf("unexpected desktop opened: %v", muxB.opened)
	}
	if len(muxA.opened) != 1 || !strings.HasPrefix(muxA.opened[0], "dev|t2|") {
		t.Fatalf("unexpected tmux opened: %v", muxA.opened)
	}

	// Location creation & cross-mux move rejection.
	created, err := CreateLocation(comp, byID["sess-b"].Location, "notes")
	if err != nil {
		t.Fatalf("CreateLocation: %v", err)
	}
	if created.Instance != "desktop::gui0" || created.WindowID != "w-notes" {
		t.Fatalf("unexpected created location: %+v", created)
	}
	if err := ChangeLocation(comp, byID["sess-a"].Location, "move", "", byID["sess-b"].Location); err == nil {
		t.Fatalf("expected error moving across different multiplexers")
	}
	if err := ChangeLocation(comp, byID["sess-a"].Location, "rename", "backend", Location{}); err != nil {
		t.Fatalf("ChangeLocation rename: %v", err)
	}
	if len(muxA.changed) != 1 || muxA.changed[0] != "rename:@1->backend" {
		t.Fatalf("unexpected tmux changed: %v", muxA.changed)
	}
}

func TestNewForConfigAndEffectiveMuxName(t *testing.T) {
	if got := EffectiveMuxName(config.Config{Mux: "tmux"}); got != "tmux" {
		t.Fatalf("single Mux = %q", got)
	}
	if got := EffectiveMuxName(config.Config{Muxes: []string{"zellij"}}); got != "zellij" {
		t.Fatalf("single Muxes = %q", got)
	}
	if got := EffectiveMuxName(config.Config{Muxes: []string{"tmux", "zellij"}}); got != "composite" {
		t.Fatalf("multi Muxes = %q", got)
	}
	ctrl := Controls("composite")
	if ctrl.ParentName != "parent Location" || ctrl.ChildName != "child Location" || !ctrl.Restore {
		t.Fatalf("unexpected composite controls: %+v", ctrl)
	}
	if def := defaultExternalLocationControls(); def.ParentName != "parent Location" || def.ChildName != "child Location" || !def.Restore {
		t.Fatalf("unexpected default external controls: %+v", def)
	}
	if m := NewForConfig(config.Config{Muxes: []string{"tmux", "zellij"}}); m == nil {
		t.Fatalf("expected non-nil composite mux")
	}
	if got := EffectiveMuxName(config.Config{Mux: "all"}); got != "composite" {
		t.Fatalf("mux=all -> %q, want composite", got)
	}
	if got := EffectiveMuxName(config.Config{Muxes: []string{"auto"}}); got != "composite" {
		t.Fatalf("muxes=[auto] -> %q, want composite", got)
	}
	expanded := ExpandAutoMuxes([]string{"auto"})
	for _, want := range []string{"tmux", "herdr", "herdr-app", "zellij", "tern", "rex"} {
		if !slices.Contains(expanded, want) {
			t.Fatalf("ExpandAutoMuxes missing %q: %v", want, expanded)
		}
	}
}

func TestProbedHerdrDetectsListeningSocket(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Herdr probing requires a Unix socket and is disabled on Windows")
	}
	dir, err := os.MkdirTemp("/tmp", "axh-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	sock := filepath.Join(dir, "h.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Skipf("unix socket listen unavailable in sandbox: %v", err)
	}
	defer ln.Close()
	t.Setenv("HERDR_SOCKET_PATH", sock)
	t.Setenv("HERDR_PANE_ID", "")
	t.Setenv("HERDR_ACTIVE_PANE_ID", "")

	// Standard herdr.Active() requires HERDR_PANE_ID (inside Herdr), while
	// probedHerdr detects the live socket even when launched from tmux.
	if currentHerdr().Active() {
		t.Fatalf("expected currentHerdr().Active() == false without HERDR_PANE_ID")
	}
	p := &probedHerdr{}
	if !p.Active() {
		t.Fatalf("expected probedHerdr.Active() == true for listening socket %s", sock)
	}
}

func TestProbedZellijDetectsLiveSessionsOutOfBand(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Zellij probing is disabled on Windows")
	}
	t.Setenv("ZELLIJ", "")
	orig := zellijListProbe
	t.Cleanup(func() { zellijListProbe = orig })

	// Only EXITED sessions -> inactive.
	zellijListProbe = func(context.Context) (string, error) {
		return "ax-smoke [Created 5d ago] (EXITED - attach to resurrect)\n", nil
	}
	p := &probedZellij{}
	if p.Active() {
		t.Fatalf("expected probedZellij.Active() == false when only EXITED sessions exist")
	}

	// Live session present -> active even without $ZELLIJ.
	zellijListProbe = func(context.Context) (string, error) {
		return "ax-smoke [Created 5d ago] (EXITED - attach to resurrect)\ndev [Created 2m ago]\n", nil
	}
	cfg := config.Config{Muxes: []string{"tmux"}}
	t.Setenv("TMUX", "")
	t.Setenv("PATH", t.TempDir())
	if got := ProbeForInventory(NewForConfig(cfg), cfg); got.Active() || BackendName(got, cfg) != "tmux" {
		t.Fatalf("escaped configured muxes: %T", got)
	}
	p2 := &probedZellij{}
	if !p2.Active() {
		t.Fatalf("expected probedZellij.Active() == true when a live Zellij session exists")
	}
}

func TestProbedDesktopUsesHerdrAppLS(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Herdr Desktop fixture requires POSIX shell scripts")
	}
	dir := t.TempDir()
	herdrApp := filepath.Join(dir, "herdr-app")
	hc := filepath.Join(dir, "hc")
	if err := os.WriteFile(herdrApp, []byte("#!/bin/sh\nif [ \"$1\" = \"ls\" ]; then printf '{\"spaces\":[]}'; exit 0; fi\nexit 2\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(hc, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("HC_SOCKET", "")
	t.Setenv("HC_TERMINAL_SOCKET", "")
	t.Setenv("HC_TERMINAL_ID", "")

	p := &probedDesktop{}
	if !p.Active() {
		t.Fatalf("expected probedDesktop.Active() == true when herdr-app ls returns spaces JSON")
	}
}

func TestProbeForInventoryRespectsExplicitNoneAndTestDoubles(t *testing.T) {
	// Explicit mux = "none" must never probe running multiplexers.
	t.Setenv("TMUX", "")
	cfgNone := config.Config{Mux: "none"}
	in := tmux{}
	if got := ProbeForInventory(in, cfgNone); got != in {
		t.Fatalf("ProbeForInventory with mux=none returned %T, want original tmux{}", got)
	}

	// Non-builtin test doubles must be returned unchanged.
	fake := &stubCompositeMux{active: false}
	if got := ProbeForInventory(fake, config.Config{}); got != fake {
		t.Fatalf("ProbeForInventory replaced non-builtin double with %T", got)
	}

	// Already-active backend must be returned unchanged.
	activeFake := &stubCompositeMux{active: true}
	if got := ProbeForInventory(activeFake, config.Config{}); got != activeFake {
		t.Fatalf("ProbeForInventory replaced already-active backend with %T", got)
	}
}

func TestCompositeRememberAndEditPreservesNativeMemberClosedHistory(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())

	// Seed pre-existing closed history in each member's native scope (as when
	// the user previously ran single-mux tmux or herdr-app before enabling mux="all").
	closedTmux := Location{Instance: "srv1", SessionID: "$9", Session: "legacy", WindowID: "@9", Window: "old-api"}
	if _, err := RememberLocations(Inventory{
		Scope: "tmux:/tmp/srv1",
		Windows: map[string]LocationRecord{
			closedTmux.Key(): {Location: closedTmux, Agents: []string{"s-old-tmux"}, Latest: []string{"s-old-tmux"}},
		},
	}); err != nil {
		t.Fatalf("seed tmux history: %v", err)
	}
	closedHerdr := Location{Instance: "core1", SessionID: "sp9", Session: "Dotfiles", WindowID: "tab9", Window: "nvim"}
	if _, err := RememberLocations(Inventory{
		Scope: "herdr-app:core1",
		Windows: map[string]LocationRecord{
			closedHerdr.Key(): {Location: closedHerdr, Agents: []string{"s-old-herdr"}, Latest: []string{"s-old-herdr"}},
		},
	}); err != nil {
		t.Fatalf("seed herdr-app history: %v", err)
	}

	liveTmux := Location{Instance: "srv1", SessionID: "$1", Session: "dev", WindowID: "@1", Window: "api"}
	liveHerdr := Location{Instance: "core1", SessionID: "sp1", Session: "Studio", WindowID: "tab1", Window: "ui"}
	comp := newCompositeMembers([]compositeMember{
		{
			name: "tmux",
			backend: &stubCompositeMux{
				active:     true,
				hasWindows: true,
				inv: Inventory{
					Scope:    "tmux:/tmp/srv1",
					Complete: true,
					Windows: map[string]LocationRecord{
						liveTmux.Key(): {Location: liveTmux, Agents: []string{"s-live-tmux"}, Latest: []string{"s-live-tmux"}},
					},
				},
			},
		},
		{
			name: "herdr-app",
			backend: &stubCompositeMux{
				active:     true,
				hasWindows: true,
				inv: Inventory{
					Scope:    "herdr-app:core1",
					Complete: true,
					Windows: map[string]LocationRecord{
						liveHerdr.Key(): {Location: liveHerdr, Agents: []string{"s-live-herdr"}, Latest: []string{"s-live-herdr"}},
					},
				},
			},
		},
	})

	inv, err := comp.Inventory()
	if err != nil {
		t.Fatalf("composite Inventory: %v", err)
	}
	recs, err := RememberLocations(inv)
	if err != nil {
		t.Fatalf("composite RememberLocations: %v", err)
	}
	wantClosedTmuxKey := wrapCompositeLocation("tmux", closedTmux).Key()
	wantClosedHerdrKey := wrapCompositeLocation("herdr-app", closedHerdr).Key()
	if _, ok := recs[wantClosedTmuxKey]; !ok {
		t.Fatalf("missing closed tmux history record %q in composite RememberLocations (got %d records)", wantClosedTmuxKey, len(recs))
	}
	if _, ok := recs[wantClosedHerdrKey]; !ok {
		t.Fatalf("missing closed herdr-app history record %q in composite RememberLocations (got %d records)", wantClosedHerdrKey, len(recs))
	}

	// Forgetting a closed location via composite EditLocationHistory must persist
	// back to the owning member's native history file.
	if _, err := EditLocationHistory(inv.Scope, func(m map[string]LocationRecord) bool {
		delete(m, wantClosedTmuxKey)
		return true
	}); err != nil {
		t.Fatalf("composite EditLocationHistory: %v", err)
	}
	nativeTmux, err := EditLocationHistory("tmux:/tmp/srv1", nil)
	if err != nil {
		t.Fatalf("read native tmux history: %v", err)
	}
	if _, exists := nativeTmux[closedTmux.Key()]; exists {
		t.Fatalf("forgotten closed tmux location survived in native history")
	}
	nativeHerdr, err := EditLocationHistory("herdr-app:core1", nil)
	if err != nil {
		t.Fatalf("read native herdr-app history: %v", err)
	}
	if _, exists := nativeHerdr[closedHerdr.Key()]; !exists {
		t.Fatalf("unrelated closed herdr-app location was lost")
	}
}

func TestCompositeCreateFilteredParent(t *testing.T) {
	primary, other := &stubCompositeMux{active: true}, &stubCompositeMux{active: true}
	m := newCompositeMembers([]compositeMember{{"tmux", primary}, {"herdr", other}})
	got, err := CreateLocation(m, Location{Instance: "herdr::"}, "work")
	if err != nil || got.Instance != "herdr::" || len(primary.created) != 0 || !slices.Equal(other.created, []string{":work"}) {
		t.Fatal(got, err, primary.created, other.created)
	}
	if err := m.RestoreWindow(got, AgentPlacement{Pane: "tmux::%1"}, false); err == nil {
		t.Fatal("cross-mux restore accepted")
	}
	other.active = false
	if _, err := CreateLocation(m, Location{Instance: "herdr::"}, "inactive"); err == nil || len(primary.created) != 0 {
		t.Fatal("inactive owner fell back to primary")
	}
}

func TestCompositeHistoryLocksAllMembersThroughEdit(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	members := map[string]string{"one": "scope-z", "two": "scope-a"}
	loc := Location{Instance: "a", SessionID: "s", WindowID: "w"}
	_, err := EditLocationHistory(members["one"], func(records map[string]LocationRecord) bool {
		records[loc.Key()] = LocationRecord{Location: loc, Agents: []string{"before"}}
		return true
	})
	if err != nil {
		t.Fatal(err)
	}
	_, err = editCompositeLocationHistory(members, func(records map[string]LocationRecord) bool {
		for _, scope := range members {
			f, err := os.OpenFile(locationHistoryPath(scope)+".lock", os.O_RDWR, 0600)
			if err != nil {
				t.Fatal(err)
			}
			err = axdir.Lock(f, false)
			f.Close()
			if !errors.Is(err, axdir.ErrLocked) {
				t.Fatalf("member %s unlocked during edit: %v", scope, err)
			}
		}
		records[wrapCompositeLocation("one", loc).Key()].Agents[0] = "after"
		return true
	})
	if err != nil {
		t.Fatal(err)
	}
	records, err := EditLocationHistory(members["one"], nil)
	if err != nil || !slices.Equal(records[loc.Key()].Agents, []string{"after"}) {
		t.Fatal(records, err)
	}
}

func TestCompositeSendAndInterruptVerifyNonVerifiedSenderMember(t *testing.T) {
	loc := Location{Instance: "z1", SessionID: "main", WindowID: "tab1"}
	paneB := Pane{
		ID:        "main/terminal_1",
		Locator:   "main/terminal_1",
		Location:  loc,
		Cmd:       "codex",
		Agent:     "codex",
		SessionID: "sess-b",
		Tag:       "sess-b",
	}
	zellijStub := &stubCompositeMux{
		active: true,
		inv: Inventory{
			Scope:    "zellij:main",
			Complete: true,
			Windows:  map[string]LocationRecord{loc.Key(): {Location: loc}},
			Panes:    []Pane{paneB},
		},
	}
	cm := newCompositeMembers([]compositeMember{{"zellij", zellijStub}})
	if err := cm.InterruptVerified("zellij::main/terminal_1", "sess-a"); err == nil {
		t.Fatal("expected InterruptVerified for sess-a to fail when pane switched to sess-b")
	}
	if err := cm.SendVerified("zellij::main/terminal_1", "sess-a", "hello", true); err == nil {
		t.Fatal("expected SendVerified for sess-a to fail when pane switched to sess-b")
	}
	if err := cm.InterruptVerified("zellij::main/terminal_1", "sess-b"); err != nil {
		t.Fatalf("expected InterruptVerified for active sess-b to succeed: %v", err)
	}
	if err := cm.SendVerified("zellij::main/terminal_1", "sess-b", "hello", true); err != nil {
		t.Fatalf("expected SendVerified for active sess-b to succeed: %v", err)
	}
}

type exportedCreatorMux struct {
	none
	createdParent []string
}

func (e *exportedCreatorMux) Active() bool { return true }
func (e *exportedCreatorMux) CreateLocation(parent Location, name string) (Location, error) {
	e.createdParent = append(e.createdParent, parent.Instance+":"+name)
	return Location{Instance: "inst1", SessionID: "$9", Session: name}, nil
}

func TestValidateParentNameAndCompositeLocationCapabilities(t *testing.T) {
	if err := ValidateParentName("tmux", "axql_test"); err != nil {
		t.Fatalf("valid tmux parent name rejected: %v", err)
	}
	for _, bad := range []string{"", " lead", "bad.name", "bad:name", "a::b", "ctrl\nname"} {
		if err := ValidateParentName("tmux", bad); err == nil {
			t.Fatalf("expected ValidateParentName(tmux, %q) to fail", bad)
		}
	}
	if err := ValidateParentName("zellij", "-flag"); err == nil {
		t.Fatal("expected zellij leading-dash name to fail")
	}

	tm := &stubCompositeMux{active: true, hasWindows: true}
	rx := &stubCompositeMux{active: true, hasWindows: true}
	cm := newCompositeMembers([]compositeMember{{"tmux", tm}, {"rex", rx}})
	cfg := config.Config{Muxes: []string{"tmux", "rex"}}

	// Ambiguous unqualified parent on composite must fail pre-flight.
	if err := CanCreateLocation(cm, cfg, Location{}, "axql_test"); err == nil {
		t.Fatal("expected unqualified composite CanCreateLocation to fail")
	}
	if err := CanCreateLocation(cm, cfg, Location{Instance: "tmux::"}, "bad.name"); err == nil {
		t.Fatal("expected invalid tmux name through composite CanCreateLocation to fail")
	}
	if err := CanCreateLocation(cm, cfg, Location{Instance: "tmux::"}, "axql_test"); err != nil {
		t.Fatalf("expected qualified composite CanCreateLocation to succeed: %v", err)
	}
	if err := CanPlaceAgent(cm, cfg, Location{}); err == nil {
		t.Fatal("expected unqualified composite CanPlaceAgent to fail")
	}
	if err := CanPlaceAgent(cm, cfg, Location{Instance: "tmux::inst", SessionID: "$1", Session: "axql_test"}); err != nil {
		t.Fatalf("expected qualified composite CanPlaceAgent to succeed: %v", err)
	}

	// Exported LocationCreator fallback works directly and through composite.
	ext := &exportedCreatorMux{}
	if loc, err := CreateLocation(ext, Location{}, "axql_test"); err != nil || loc.Session != "axql_test" || loc.SessionID != "$9" {
		t.Fatalf("CreateLocation(LocationCreator) = (%+v, %v)", loc, err)
	}
	cmExt := newCompositeMembers([]compositeMember{{"tmux", ext}})
	if loc, err := CreateLocation(cmExt, Location{Instance: "tmux::"}, "axql_test"); err != nil || loc.Session != "axql_test" || loc.Instance != "tmux::inst1" {
		t.Fatalf("composite CreateLocation(LocationCreator) = (%+v, %v)", loc, err)
	}
}
