package service

import (
	"errors"
	"slices"
	"testing"

	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/peerlink"
	"github.com/agentswitch-org/ax/internal/session"
)

func TestRexReportAndRelayFocusNativeSession(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	loc := mux.Location{Instance: "rex:server", SessionID: "session:12345678-1234-4321-9876-000000000001", Session: "work", WindowID: "window:12345678-1234-4321-9876-000000000002", Window: "dev"}
	block := "block:12345678-1234-4321-9876-000000000003"
	fm := &fakeMux{active: true, inv: mux.Inventory{
		Scope: "rex:fixture", Complete: true,
		Panes:   []mux.Pane{{ID: block, Locator: block, Cmd: "agy", Cwd: t.TempDir(), Location: loc}},
		Windows: map[string]mux.LocationRecord{loc.Key(): {Location: loc}},
	}, screens: map[string]string{block: "Live Rex screen\n"}}
	svc := New(Options{Mux: fm, LoadConfig: func() (config.Config, error) {
		return config.Config{Mux: "rex", Harnesses: []config.Harness{{Name: "agy", Format: "antigravity"}}}, nil
	}, IndexSessions: func(config.Config) []session.Session { return nil }})
	ctx := t.Context()
	rep, err := svc.BuildLocalReport(ctx)
	if err != nil || rep.Capability == nil || !rep.Capability.RexLocations || rep.Capability.TernLocations || len(rep.Locations) != 1 || len(rep.Locations[0].Agents) != 1 {
		t.Fatalf("Rex report: %+v, %v", rep, err)
	}
	key := rep.Locations[0].Agents[0]
	_, _, peers := unpackPeerReport("mac", rep)
	if len(peers) != 1 || peers[0].Mux != "rex" || peers[0].Instance != "mac::"+loc.Instance || !slices.Equal(peers[0].Agents, []string{"mac/" + key}) {
		t.Fatalf("peer lost native Session or Location: %+v", peers)
	}
	turns, err := svc.Turns(ctx, key, 10, true)
	if err != nil || len(turns) != 1 || turns[0].Text != "Live Rex screen" {
		t.Fatalf("preview: %+v, %v", turns, err)
	}
	target := toTargetLocation(loc)
	req := peerlink.LocationReq{Location: *toPeerLinkLocation(&target, ""), Verb: "native-focus-session", Value: key}
	res, err := svc.LocalRelayLocation(ctx, peerlink.MethodRexLocation, req)
	if err != nil || res.PaneID != block || !slices.Equal(fm.focused, []string{block}) {
		t.Fatalf("focus: %+v, %v, %v", res, err, fm.focused)
	}
	if _, err := svc.LocalRelayLocation(ctx, peerlink.MethodTernLocation, req); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("wrong method: %v", err)
	}
	for _, inst := range []string{"", "mac::" + loc.Instance, "rex::" + loc.Instance, "rex:stale"} {
		req.Location.Instance = inst
		if _, err := svc.LocalRelayLocation(ctx, peerlink.MethodRexLocation, req); err == nil {
			t.Fatalf("accepted %q", inst)
		}
	}
	if len(fm.focused) != 1 {
		t.Fatalf("stale actions focused %v", fm.focused)
	}
	if err := validateRelayDestination("mac", &target); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("accepted unqualified peer target: %v", err)
	}
	target.Instance = "rex::rex:server"
	wireTarget := toPeerLinkLocation(&target, "")
	if got := fromPeerLinkLocation(wireTarget, "rex"); got.Instance != "rex::rex::rex:server" {
		t.Fatalf("lost same-named host: %+v", got)
	}
}

func TestRexRawPaneAddressesDoNotExposeLiveData(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	const block = "block:12345678-1234-4321-9876-000000000003"
	for _, id := range []string{"%99", "tmux::%99", block, "rex::" + block} {
		fm := &fakeMux{active: true, inv: mux.Inventory{
			Panes: []mux.Pane{{ID: id, Cmd: "zsh"}},
		}, screens: map[string]string{id: "private shell output"}}
		svc := New(Options{
			Mux:        fm,
			LoadConfig: func() (config.Config, error) { return config.Default(), nil },
			IndexSessions: func(config.Config) []session.Session {
				t.Fatal("raw address reached Session resolution")
				return nil
			},
		})
		turns, status, err := svc.TurnsWithStatus(t.Context(), id, 20, true)
		if !errors.Is(err, ErrNotFound) || len(turns) != 0 || !status.Empty() {
			t.Fatalf("read %q: turns=%v status=%+v err=%v", id, turns, status, err)
		}
		err = svc.Send(t.Context(), SendOptions{ID: id, Text: "status", Enter: true, ResumeIfStopped: true})
		if !errors.Is(err, ErrNotFound) || len(fm.sent) != 0 || len(fm.opened) != 0 {
			t.Fatalf("send %q: sent=%v opened=%v err=%v", id, fm.sent, fm.opened, err)
		}
	}
}

func TestRexRestoreRequiresNativeIDs(t *testing.T) {
	const parent = "session:12345678-1234-4321-9876-000000000001"
	const window = "window:12345678-1234-4321-9876-000000000002"
	saved := mux.LocationRecord{Location: mux.Location{Instance: "rex::rex:old", Session: "project", Window: "code", SessionID: parent, WindowID: window}}
	live := saved
	live.Instance = "rex::rex:new"
	live.WindowID = "window:12345678-1234-4321-9876-000000000003"
	if _, ok := matchLiveTarget(saved, []mux.LocationRecord{live}, nil); ok {
		t.Fatal("matched labels instead of window ID")
	}
	live.WindowID = window
	live.Window = "renamed"
	if got, ok := matchLiveTarget(saved, []mux.LocationRecord{live}, nil); !ok || got.Key() != live.Key() {
		t.Fatal("lost renamed native window")
	}
	if s, w := parseTargetFilter("rex::" + parent + "/" + window); s != parent || w != window {
		t.Fatalf("split native IDs: %q %q", s, w)
	}
}
