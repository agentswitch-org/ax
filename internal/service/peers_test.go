package service

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/state"
	"github.com/agentswitch-org/ax/internal/wire"
)

func TestPeerGraphOneHopMergesSessionsAndLocations(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	done := make(chan struct{})
	svc := New(Options{
		LoadConfig: func() (config.Config, error) {
			return config.Config{
				Mux: "none",
				Hosts: []config.Host{
					{Name: "cx-001", Transport: "ssh cx-001"},
					{Name: "offline-box", Transport: "ssh offline-box"},
				},
			}, nil
		},
		IndexSessions: func(config.Config) []session.Session {
			return []session.Session{
				{Details: session.Details{ID: "local-1", Harness: "claude", Name: "Local work"}},
			}
		},
		FetchPeer: func(_ context.Context, h config.Host) (wire.Report, error) {
			if h.Name == "offline-box" {
				return wire.Report{}, errors.New("unreachable")
			}
			defer func() {
				select {
				case <-done:
				default:
					close(done)
				}
			}()
			return wire.Report{
				SchemaVersion: wire.SchemaVersion,
				Hostname:      "cx-001",
				ActiveMuxes:   []string{"tmux"},
				Sessions: []wire.Session{
					{
						Details: session.Details{ID: "rem-1", Harness: "codex", Name: "Build lab"},
						Runtime: state.Runtime{State: state.Live, Activity: state.Working},
					},
					{
						// Transitively forwarded session from a third host must be dropped!
						Details: session.Details{ID: "cx-004/forwarded-99", Harness: "claude", Name: "Should drop"},
						Runtime: state.Runtime{State: state.Live},
					},
				},
				Locations: []wire.Location{
					{
						Instance:    "tmux:default",
						SessionID:   "$1",
						Session:     "work",
						WindowID:    "@2",
						Window:      "codex",
						DisplayName: "codex",
						DisplayPath: "work / codex",
						Agents:      []string{"rem-1", "cx-004/forwarded-99"},
						Dirs:        []string{"/home/worker/proj"},
					},
				},
			}, nil
		},
	})

	// First Snapshot triggers non-blocking peer fetch immediately.
	snap1, err := svc.Snapshot(context.Background(), ListOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(snap1.Sessions) < 1 {
		t.Fatalf("expected local session immediately")
	}

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for async peer fetch")
	}
	// Give refreshPeerAsync a moment to commit the peer cache entry.
	deadline := time.Now().Add(time.Second)
	var snap2 Snapshot
	for time.Now().Before(deadline) {
		snap2, err = svc.Snapshot(context.Background(), ListOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if snap2.PeerStatus["cx-001"] == "online" {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}

	if snap2.PeerStatus["cx-001"] != "online" {
		t.Fatalf("cx-001 peer status = %q, want online", snap2.PeerStatus["cx-001"])
	}
	var foundRem, foundForwarded bool
	var remLocKey string
	for _, s := range snap2.Sessions {
		if s.Host == "cx-001" && s.ID == "rem-1" {
			foundRem = true
			remLocKey = s.LocationKey
		}
		if s.ID == "cx-004/forwarded-99" {
			foundForwarded = true
		}
	}
	if !foundRem {
		t.Fatalf("missing 1-hop remote session rem-1 in %+v", snap2.Sessions)
	}
	if foundForwarded {
		t.Fatalf("transitively forwarded session was not stripped")
	}
	if len(snap2.Locations) != 1 || !snap2.Locations[0].Remote || snap2.Locations[0].Host != "cx-001" {
		t.Fatalf("unexpected peer locations: %+v", snap2.Locations)
	}
	if remLocKey != snap2.Locations[0].Key {
		t.Fatalf("remote session LocationKey = %q, want %q", remLocKey, snap2.Locations[0].Key)
	}
	if len(snap2.Locations[0].Agents) != 1 || snap2.Locations[0].Agents[0] != "cx-001/rem-1" {
		t.Fatalf("remote location agents = %v, want [cx-001/rem-1]", snap2.Locations[0].Agents)
	}

	// Mutating a remote peer Location locally must be rejected cleanly.
	remMuxLoc := mux.Location{Instance: snap2.Locations[0].Instance, SessionID: "$1", WindowID: "@2"}
	if _, err := svc.CreateLocation(context.Background(), remMuxLoc, "new"); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("CreateLocation on remote peer = %v, want ErrInvalidInput", err)
	}
	if err := svc.ChangeLocation(context.Background(), "", remMuxLoc, "rename", "x", mux.Location{}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("ChangeLocation on remote peer = %v, want ErrInvalidInput", err)
	}
	if _, err := svc.MoveSession(context.Background(), "local-1", remMuxLoc); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("MoveSession into remote peer = %v, want ErrInvalidInput", err)
	}
}
