package service

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/peerlink"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/state"
	"github.com/agentswitch-org/ax/internal/wire"
	"github.com/google/uuid"
)

func TestDraftOldPeerAndLostStageReceipt(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	cfg := config.Config{Mux: "none", Hosts: []config.Host{{Name: "ssh", Transport: "ssh example"}}}
	row := wire.Session{Details: session.Details{ID: "same"}, Managed: true, Runtime: state.Runtime{State: state.Live, ManagedRunID: "run"}}
	report := wire.Report{SchemaVersion: wire.SchemaVersion, Sessions: []wire.Session{row}}
	s := New(Options{Mux: mux.New("none"), LoadConfig: func() (config.Config, error) { return cfg, nil },
		IndexSessions: func(config.Config) []session.Session { return []session.Session{{Details: row.Details}} }})
	defer setRemoteHostExec(func(_ context.Context, argv []string) ([]byte, error) {
		if !strings.Contains(strings.Join(argv, " "), "list") {
			t.Fatalf("unexpected legacy peer command: %q", argv)
		}
		return json.Marshal(report)
	})()
	conn := &peerlink.Conn{}
	closePeer, err := s.ActivateRelayPeer("old", "old-node", true, conn, wire.Capability{})
	if err != nil {
		t.Fatal(err)
	}
	defer closePeer()
	s.ApplyRelayReport("old", conn, report)
	ctx := t.Context()
	local, err := s.DraftKey(ctx, "same")
	if err != nil {
		t.Fatal(err)
	}
	remote, err := s.DraftKey(ctx, "old/same")
	if err != nil || remote == local {
		t.Fatal("host isolation", local, remote, err)
	}
	opts := SendOptions{ID: "old/same", RunID: "run", RequestID: uuid.NewString(), Text: "private text"}
	if err := s.Send(ctx, opts); !errors.Is(err, ErrNotFound) {
		t.Fatalf("legacy relay: %v", err)
	}
	opts.ID = "ssh/same"
	calls := 0
	remoteHostExecMu.Lock()
	prev := remoteHostExecStdin
	remoteHostExecStdin = func(_ context.Context, argv []string, stdin []byte) ([]byte, error) {
		calls++
		var got SendOptions
		if json.Unmarshal(stdin, &got) != nil || got.ID != "same" || got.RunID != opts.RunID || got.Text != opts.Text || got.Enter || strings.Contains(strings.Join(argv, " "), opts.Text) {
			t.Error("unsafe SSH stage request")
		}
		return nil, io.ErrUnexpectedEOF
	}
	remoteHostExecMu.Unlock()
	defer func() {
		remoteHostExecMu.Lock()
		remoteHostExecStdin = prev
		remoteHostExecMu.Unlock()
	}()
	for _, cap := range []*wire.Capability{nil, {}, {StageDraft: true}} {
		report.Capability = cap
		if cap != nil && cap.StageDraft {
			report.Sessions[0].ManagedRunID = "new-run"
		}
		if err := s.Send(ctx, opts); !errors.Is(err, ErrNotFound) || calls != 0 {
			t.Fatalf("old or changed peer received draft: %v, calls=%d", err, calls)
		}
	}
	report.Sessions[0].ManagedRunID = "run"
	for range 2 {
		if err := s.Send(ctx, opts); !errors.Is(err, ErrDeliveryUnknown) || calls != 1 {
			t.Fatalf("lost receipt: %v, calls=%d", err, calls)
		}
	}
	opts.RunID = "next"
	if err := s.Send(ctx, opts); !errors.Is(err, ErrInvalidInput) || calls != 1 {
		t.Fatal("reused stage receipt with another run", err)
	}
	opts.RunID = "run"
	for _, input := range []SendOptions{
		{ID: opts.ID, RunID: opts.RunID, Text: "submit", Enter: true},
		{ID: opts.ID, RunID: opts.RunID, Interrupt: true},
		{ID: "old/same", RunID: opts.RunID, Text: "submit", Enter: true},
		{ID: "old/same", RunID: opts.RunID, Interrupt: true},
	} {
		if err := s.Send(ctx, input); !errors.Is(err, ErrInvalidInput) || calls != 1 {
			t.Fatalf("pinned input must not use a peer transport: %+v: %v", input, err)
		}
	}
}
