package service

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"testing"

	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/peerlink"
	"github.com/agentswitch-org/ax/internal/session"
)

func TestManagedClientTmuxControls(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	loc := mux.Location{Instance: "1:2", SessionID: "$1", WindowID: "@1"}
	other := loc
	other.WindowID = "@2"
	fm := &fakeMux{active: true, inv: mux.Inventory{Scope: "tmux:" + filepath.Join(t.TempDir(), "sock"), Complete: true,
		Windows: map[string]mux.LocationRecord{loc.Key(): {Location: loc}, other.Key(): {Location: other}},
		Panes: []mux.Pane{
			{ID: "%1", Cmd: "zsh", Location: loc},
			{ID: "%2", Cmd: "zsh", Location: loc},
			{ID: "%3", Cmd: "zsh", Location: other},
		},
	}}
	svc := New(Options{Mux: fm, LoadConfig: func() (config.Config, error) { return config.Config{Mux: "tmux"}, nil },
		IndexSessions: func(config.Config) []session.Session { return nil }})
	origRun, origLook := tmuxQueryRunner, tmuxLookPath
	t.Cleanup(func() { tmuxQueryRunner, tmuxLookPath = origRun, origLook })
	tmuxLookPath = func(string) (string, error) { return "tmux", nil }
	var writes int
	tmuxQueryRunner = func(_ context.Context, _, _ string, args ...string) ([]byte, error) {
		if slices.Contains(args, "list-windows") {
			return nil, nil
		}
		if slices.Contains(args, "list-panes") {
			if slices.Contains(args, tmuxWindowPanesFormat) {
				return []byte("%1\t0\t0\t49\t40\t100\t40\t0\t1\tax\t/work\tAX\t\t0\n%2\t50\t0\t50\t40\t100\t40\t0\t0\tzsh\t/work\tShell\t\t0\n"), nil
			}
			if slices.Contains(args, "$1:@2") {
				return []byte("$1\t@2\t%3\n"), nil
			}
			return []byte("$1\t@1\t%1\n$1\t@1\t%2\n"), nil
		}
		writes++
		return nil, nil
	}
	ctx := t.Context()
	before, err := svc.PlanLocationTerminal(ctx, loc)
	if err != nil {
		t.Fatal(err)
	}
	// Neither the title nor a Session selection changes. Only AX's new
	// inventory knows that the first shell attached to a managed run.
	fm.inv.Panes[0].Managed = true
	if _, err := svc.FinalizeSessionTerminal(ctx, before); err == nil || svc.CheckViewer(ctx, &before) == nil {
		t.Fatal("viewer survived foreground change")
	}
	for _, id := range []string{"", "%1", "%2", "tmux::%1"} {
		if _, err := svc.PlanLocationTerminalWithOptions(ctx, loc, id, TerminalOptions{}); !errors.Is(err, ErrInvalidInput) {
			t.Errorf("window viewer %q: %v", id, err)
		}
	}
	if _, err := svc.ResolvePaneStream(ctx, loc, "tmux::%1"); !errors.Is(err, ErrInvalidInput) {
		t.Fatal("client stream", err)
	}
	if _, err := svc.ResolvePaneStream(ctx, loc, "%2"); err != nil {
		t.Fatal("neighbor shell stream", err)
	}
	if _, err := svc.PlanLocationTerminal(ctx, other); err != nil {
		t.Fatal("unrelated shell viewer", err)
	}
	if layout, err := svc.TargetLayout(ctx, loc); err != nil || len(layout.Panes) != 2 {
		t.Fatal("read-only geometry lost", layout, err)
	}
	for _, action := range []string{"close_pane", "split_h", "split_v", "focus_pane", "zoom_pane", "next_layout", "swap_pane", "resize_pane", "new_target"} {
		for _, id := range []string{"", "%1", "%2"} {
			_, err := svc.TargetAction(ctx, TargetActionOptions{Location: toTargetLocation(loc), Action: action, PaneID: id, Direction: "right"})
			if !errors.Is(err, ErrInvalidInput) {
				t.Errorf("%s %q: %v", action, id, err)
			}
		}
	}
	if writes != 0 {
		t.Fatalf("dispatched %d protected native commands", writes)
	}
	if _, err := svc.TargetAction(ctx, TargetActionOptions{Location: toTargetLocation(loc), Action: "focus_pane", PaneID: "%2"}); err != nil || writes != 1 {
		t.Fatal("explicit shell focus", writes, err)
	}
	parent := loc
	parent.WindowID = ""
	for _, address := range []mux.Location{loc, parent} {
		if err := svc.ChangeLocation(ctx, "", address, "close", "", mux.Location{}); !errors.Is(err, ErrInvalidInput) {
			t.Errorf("close %v: %v", address, err)
		}
		plan := PlanLocationRemoval(&fm.inv, fm.inv.Windows, []mux.Location{address}, false)
		if _, err := plan.Apply(config.Config{Mux: "tmux"}, fm); !errors.Is(err, ErrInvalidInput) {
			t.Errorf("batch close %v: %v", address, err)
		}
	}
	if err := svc.ChangeLocation(ctx, "", other, "swap", "", loc); !errors.Is(err, ErrInvalidInput) {
		t.Fatal("swap destination", err)
	}
	fm.inv.Panes[0].Location.SessionID = "$9"
	if _, err := svc.ResolvePaneStream(ctx, loc, "%1"); !errors.Is(err, ErrInvalidInput) {
		t.Fatal("linked managed pane", err)
	}
}

func TestManagedClientRexControls(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	loc := mux.Location{Instance: "rex:server", SessionID: "session:s", WindowID: "window:w"}
	p := mux.Pane{ID: "block:a", PID: 123, Cmd: "sh", Location: loc}
	fm := &fakeMux{active: true, inv: mux.Inventory{Scope: "rex:server", Complete: true,
		Windows: map[string]mux.LocationRecord{loc.Key(): {Location: loc}}, Panes: []mux.Pane{p}}}
	svc := New(Options{Mux: fm, LoadConfig: func() (config.Config, error) { return config.Config{Mux: "rex"}, nil }})
	ctx := t.Context()
	shell, err := svc.PlanLocationTerminalWithOptions(ctx, loc, p.ID, TerminalOptions{})
	if err != nil {
		t.Fatal(err)
	}
	fm.inv.Panes[0].Managed = true
	if _, err := svc.FinalizeSessionTerminal(ctx, shell); err == nil {
		t.Fatal("Rex screen followed a shell into AX")
	}
	if _, err := svc.PlanLocationTerminalWithOptions(ctx, loc, p.ID, TerminalOptions{}); err == nil {
		t.Fatal("Rex client offered as shell")
	}
	for _, verb := range []string{"focus", "native-focus", "close", "native-close", "rename"} {
		target := toTargetLocation(loc)
		_, err := svc.LocalRelayLocation(ctx, peerlink.MethodRexLocation, peerlink.LocationReq{Verb: verb, Location: *toPeerLinkLocation(&target, "")})
		if !errors.Is(err, ErrInvalidInput) {
			t.Errorf("relay %s: %v", verb, err)
		}
	}
	other := loc
	other.WindowID = "window:other"
	for _, action := range []mux.RexLayoutAction{{Action: "focus_pane", Block: p.ID}, {Action: "resize_pane", Other: p.ID}, {Action: "close_pane", Block: p.ID}} {
		if err := checkRexControl(&fm.inv, loc, action, "block:b"); !errors.Is(err, ErrInvalidInput) {
			t.Errorf("Rex %s: %v", action.Action, err)
		}
	}
	if err := checkRexControl(&fm.inv, other, mux.RexLayoutAction{Action: "next_target", Window: loc.WindowID}, "block:b"); !errors.Is(err, ErrInvalidInput) {
		t.Fatal("cycle into managed window", err)
	}
}
