package app

import (
	"errors"
	"testing"

	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/meta"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/service"
	"github.com/agentswitch-org/ax/internal/session"
)

func TestLifecycleBackgroundNeverResumesTerminalHandles(t *testing.T) {
	isolate(t)
	mx := &countedPaneMux{}
	rows := []session.Session{
		{Details: session.Details{ID: "proc-0123456789abcdef01234567", Harness: "claude"}, NonAgent: true},
		{Details: session.Details{ID: "pane-0123456789abcdef01234567", Harness: "claude"}, LivePane: "%1"},
		{Details: session.Details{ID: "stopped", Harness: "claude"}},
	}
	a := App{mux: mx}
	n, err := a.openWindows(nomuxChoice().Config, rows, rows, nil)
	if err != nil || n != 1 || len(mx.opens) != 1 || mx.opens[0].sessionID != "stopped" || mx.opens[0].focus || len(mx.focuses) != 0 || mx.reads != 1 {
		t.Fatalf("opened=%d windows=%+v focuses=%v scans=%d err=%v", n, mx.opens, mx.focuses, mx.reads, err)
	}
}

func TestLifecycleRejectsStaleSelectionBeforeWindowLookup(t *testing.T) {
	isolate(t)
	for _, row := range []session.Session{
		{Details: session.Details{ID: "chat", Harness: "claude"}, ManagedRunID: "old"},
		{Details: session.Details{ID: "peer/chat", Harness: "claude"}},
		{Details: session.Details{ID: "pane-0123456789abcdef01234567"}, Host: "other", LivePane: "%1"},
	} {
		mx := &countedPaneMux{}
		mx.panes = []mux.Pane{{ID: "%1", SessionID: row.ID, Tag: row.ID}}
		batch := service.OpenBatch{Mux: mx, Config: config.Default(), Focus: true}
		if _, err := batch.Visit(t.Context(), row); err == nil || mx.reads != 0 || len(mx.focuses) != 0 || len(mx.opens) != 0 {
			t.Fatalf("stale row reached mux: %s reads=%d focus=%v opens=%v error=%v", session.Key(row), mx.reads, mx.focuses, mx.opens, err)
		}
	}
}

func TestLifecycleSelectionPreservesManagedPrefixPin(t *testing.T) {
	isolate(t)
	mx := &recordingWindowMux{}
	picked := session.Session{Details: session.Details{ID: "short", Harness: "claude"}}
	full := picked
	full.ID, full.Managed, full.ManagedRunID = "short-long", true, "expired"
	cfg := config.Default()
	rows := []session.Session{picked}
	n, err := (App{mux: mx}).openWindows(cfg, rows, []session.Session{full}, nil)
	if n != 0 || !errors.Is(err, service.ErrManagedChanged) || len(mx.opens) != 0 {
		t.Fatalf("lost generation on prefix expansion: opened=%d windows=%v error=%v", n, mx.opens, err)
	}
	other := full
	other.ID = "short-other"
	if n, err = (App{mux: mx}).openWindows(cfg, rows, []session.Session{full, other}, nil); n != 0 || !errors.Is(err, service.ErrAmbiguousID) || len(mx.opens) != 0 {
		t.Fatalf("ambiguous prefix opened a Session: opened=%d windows=%v error=%v", n, mx.opens, err)
	}
}

func TestLifecycleDirectPeerVisitRejectsChangedEndpoint(t *testing.T) {
	isolate(t)
	writeAppCfg(t, "auto_stores=false\n[[host]]\nname='peer'\ntransport='ssh new-host'\nshell='posix'\n")
	local, remote := captureExec(t)
	expectExit(t, 1)
	row := session.Session{Host: "peer", Details: session.Details{ID: "chat", Harness: "claude"}}
	choice := nomuxChoice(row)
	choice.Config.Hosts = []config.Host{{Name: "peer", Transport: "ssh old-host", Shell: "posix"}}
	captureStderr(t, func() { (App{mux: inactiveMux{}}).act(choice) })
	if len(*local)+len(*remote) != 0 || !meta.OpenedAt("peer/chat").IsZero() || !meta.OpenedAt("chat").IsZero() {
		t.Fatal("repointed peer visited or marked opened")
	}
}

func TestLifecycleOpenedRequiresExactSessionKey(t *testing.T) {
	isolate(t)
	row := session.Session{Details: session.Details{ID: "chat"}, NonAgent: true}
	recordOpened(row)
	if !meta.OpenedAt("chat").IsZero() {
		t.Fatal("non-agent focus recorded Session activity")
	}
	row.NonAgent, row.Host, row.ID = false, "peer", "nested/chat"
	if err := service.RecordOpened(row); !errors.Is(err, service.ErrInvalidInput) || !meta.OpenedAt("peer/nested/chat").IsZero() {
		t.Fatalf("accepted forwarded key: %v", err)
	}
	row.ID = "chat"
	recordOpened(row)
	if meta.OpenedAt("peer/chat").IsZero() || !meta.OpenedAt("chat").IsZero() {
		t.Fatal("peer visit did not preserve its host")
	}
}

func TestLifecycleNewRejectsPeerTargetWithoutLocalFallback(t *testing.T) {
	isolate(t)
	mx := &targetLaunch{}
	cfg := config.Config{Hosts: []config.Host{{Name: "peer", Transport: "ssh peer"}}}
	loc := mux.Location{Instance: "peer::mux", SessionID: "$1", WindowID: "@1"}
	err := service.LaunchInteractiveWindow(cfg, mx, loc, "", "", mux.AgentPlacement{Command: "fixture"})
	if !errors.Is(err, service.ErrInvalidInput) || len(mx.opens)+len(mx.parents)+len(mx.splits) != 0 {
		t.Fatalf("wrong-host Target reached local launch: %+v, %v", mx, err)
	}
}
