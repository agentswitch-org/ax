package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/peerlink"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/wire"
	"github.com/gorilla/websocket"
)

func attachTestRelayPeer(t *testing.T, gw *Service, host, nodeID string, cap wire.Capability, rep wire.Report, rpc peerlink.RPCHandler) (*peerlink.Conn, func()) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ws, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		conn := peerlink.NewConn(ws, peerlink.Handlers{OnRPC: rpc})
		_ = conn.Run(r.Context())
	}))
	ws, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(srv.URL, "http"), nil)
	if err != nil {
		srv.Close()
		t.Fatal(err)
	}
	conn := peerlink.NewConn(ws, peerlink.Handlers{})
	go func() { _ = conn.Run(t.Context()) }()

	unregister, err := gw.ActivateRelayPeer(host, nodeID, true, conn, cap)
	if err != nil {
		_ = conn.Close()
		srv.Close()
		t.Fatal(err)
	}
	if rep.SchemaVersion > 0 {
		gw.ApplyRelayReport(host, conn, rep)
	}
	cleanup := func() {
		unregister()
		_ = conn.Close()
		srv.Close()
	}
	t.Cleanup(cleanup)
	return conn, cleanup
}

func peerServiceRPCHandler(peerSvc *Service) peerlink.RPCHandler {
	return func(ctx context.Context, method string, payload json.RawMessage) (any, error) {
		switch method {
		case peerlink.MethodReport:
			rep, err := peerSvc.BuildLocalReport(ctx)
			if err != nil {
				code, msg := ClassifyServiceErr(err)
				return nil, &peerlink.RPCError{Code: code, Message: msg}
			}
			return rep, nil
		case peerlink.MethodLocation, peerlink.MethodTernLocation, peerlink.MethodRexLocation:
			var req peerlink.LocationReq
			if err := json.Unmarshal(payload, &req); err != nil {
				return nil, &peerlink.RPCError{Code: peerlink.ErrCodeInvalidInput, Message: err.Error()}
			}
			res, err := peerSvc.LocalRelayLocation(ctx, method, req)
			if err != nil {
				code, msg := ClassifyServiceErr(err)
				return nil, &peerlink.RPCError{Code: code, Message: msg}
			}
			return res, nil
		case peerlink.MethodAXQL:
			var req peerlink.AXQLReq
			if err := json.Unmarshal(payload, &req); err != nil {
				return nil, &peerlink.RPCError{Code: peerlink.ErrCodeInvalidInput, Message: err.Error()}
			}
			res, err := peerSvc.LocalPeerAXQL(ctx, req)
			if err != nil {
				code, msg := ClassifyServiceErr(err)
				return nil, &peerlink.RPCError{Code: code, Message: msg}
			}
			return res, nil
		default:
			return nil, &peerlink.RPCError{Code: peerlink.ErrCodeInvalidInput, Message: "unknown rpc method " + method}
		}
	}
}

func setRemoteHostExecStdinForTest(t *testing.T, fn func(context.Context, []string, []byte) ([]byte, error)) {
	t.Helper()
	remoteHostExecMu.Lock()
	prev := remoteHostExecStdin
	remoteHostExecStdin = fn
	remoteHostExecMu.Unlock()
	t.Cleanup(func() {
		remoteHostExecMu.Lock()
		remoteHostExecStdin = prev
		remoteHostExecMu.Unlock()
	})
}

func TestCreateLocationOnHostRelayTmuxCompositeAndPolicy(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("AX_CONFIG", filepath.Join(t.TempDir(), "config.toml"))

	peerMux := &axqlPlaceTestMux{
		fakeMux: &fakeMux{
			active: true,
			inv: mux.Inventory{
				Scope:    "tmux:peer-fixture",
				Complete: true,
				Windows:  map[string]mux.LocationRecord{},
			},
		},
	}

	var peerPolicy atomic.Pointer[config.PeerPolicyConfig]
	peerPolicy.Store(&config.PeerPolicyConfig{})

	peerSvc := New(Options{
		LocalOnly: true,
		Mux:       peerMux,
		LoadConfig: func() (config.Config, error) {
			cfg := config.Default()
			cfg.NodeID = "peer-node-1"
			cfg.Mux = "tmux"
			cfg.PeerPolicy = *peerPolicy.Load()
			return cfg, nil
		},
		IndexSessions: func(config.Config) []session.Session { return nil },
	})

	gwSvc := New(Options{
		Mux: mux.New("none"),
		LoadConfig: func() (config.Config, error) {
			cfg := config.Default()
			cfg.NodeID = "gateway-node-1"
			cfg.Mux = "none"
			return cfg, nil
		},
		IndexSessions: func(config.Config) []session.Session { return nil },
	})

	rep, err := peerSvc.BuildLocalReport(t.Context())
	if err != nil {
		t.Fatalf("BuildLocalReport: %v", err)
	}
	if rep.Capability == nil || !rep.Capability.RemoteLocations || !rep.Capability.RemoteAXQL || len(rep.Capability.PeerScopes) == 0 {
		t.Fatalf("peer report missing remote capabilities: %+v", rep.Capability)
	}

	attachTestRelayPeer(t, gwSvc, "box", "peer-node-1", *rep.Capability, rep, peerServiceRPCHandler(peerSvc))

	// 1. Top-level parent creation on remote tmux peer via CreateLocationOnHost.
	created, err := gwSvc.CreateLocationOnHost(t.Context(), "box", mux.Location{}, "alpha")
	if err != nil {
		t.Fatalf("CreateLocationOnHost(box, empty, alpha): %v", err)
	}
	if !strings.HasPrefix(created.Instance, "box::") || created.Session != "alpha" || created.SessionID == "" {
		t.Fatalf("unexpected created location: %+v", created)
	}

	// 2. Caller capability enforcement BEFORE peer I/O: missing remote:write and location:write.
	noRemoteCaps, _ := CapabilitiesFromScopes([]string{ScopeLocationWrite}, false)
	if _, err := gwSvc.CreateLocationOnHost(WithCapabilities(t.Context(), noRemoteCaps), "box", mux.Location{}, "blocked"); !errors.Is(err, ErrForbidden) {
		t.Fatalf("missing remote:write err = %v, want ErrForbidden", err)
	}
	noLocCaps, _ := CapabilitiesFromScopes([]string{ScopeRemoteWrite, ScopeMetadataWrite}, false)
	if _, err := gwSvc.CreateLocationOnHost(WithCapabilities(t.Context(), noLocCaps), "box", mux.Location{}, "blocked"); !errors.Is(err, ErrForbidden) {
		t.Fatalf("missing location:write err = %v, want ErrForbidden", err)
	}
	// Caller with remote:write + location:write succeeds.
	okCaps, _ := CapabilitiesFromScopes([]string{ScopeRemoteWrite, ScopeLocationWrite}, false)
	if _, err := gwSvc.CreateLocationOnHost(WithCapabilities(t.Context(), okCaps), "box", mux.Location{}, "beta"); err != nil {
		t.Fatalf("authorized CreateLocationOnHost failed: %v", err)
	}

	// 3. Receiving peer [peer_policy]: read_only=true denies with ErrForbidden.
	peerPolicy.Store(&config.PeerPolicyConfig{ReadOnly: true})
	if _, err := gwSvc.CreateLocationOnHost(t.Context(), "box", mux.Location{}, "denied-ro"); !errors.Is(err, ErrForbidden) {
		t.Fatalf("peer_policy read_only err = %v, want ErrForbidden", err)
	}

	// 4. Receiving peer [peer_policy]: allow_remote_locations=false denies with ErrForbidden.
	peerPolicy.Store(&config.PeerPolicyConfig{AllowRemoteLocations: new(false)})
	if _, err := gwSvc.CreateLocationOnHost(t.Context(), "box", mux.Location{}, "denied-loc"); !errors.Is(err, ErrForbidden) {
		t.Fatalf("peer_policy allow_remote_locations=false err = %v, want ErrForbidden", err)
	}
	// Peer report reflects RemoteLocations=false when allow_remote_locations=false.
	repDenied, err := peerSvc.BuildLocalReport(t.Context())
	if err != nil || repDenied.Capability == nil || repDenied.Capability.RemoteLocations || !repDenied.Capability.RemoteAXQL {
		t.Fatalf("unexpected capability under allow_remote_locations=false: %+v, %v", repDenied.Capability, err)
	}

	// 5. Composite peer: ambiguous empty parent creation fails with clear disambiguation error;
	// explicit mux::name succeeds and returns host-qualified composite Location.
	peerPolicy.Store(&config.PeerPolicyConfig{})
	compMux := &axqlCompositePlaceTestMux{
		axqlPlaceTestMux: &axqlPlaceTestMux{
			fakeMux: &fakeMux{
				active: true,
				inv: mux.Inventory{
					Scope:    "composite:tmux:1|rex:2",
					Complete: true,
					Windows:  map[string]mux.LocationRecord{},
				},
			},
		},
		members: []string{"tmux", "rex"},
	}
	compPeer := New(Options{
		LocalOnly: true,
		Mux:       compMux,
		LoadConfig: func() (config.Config, error) {
			cfg := config.Default()
			cfg.NodeID = "comp-node-1"
			cfg.Muxes = []string{"tmux", "rex"}
			return cfg, nil
		},
		IndexSessions: func(config.Config) []session.Session { return nil },
	})
	compRep, err := compPeer.BuildLocalReport(t.Context())
	if err != nil {
		t.Fatalf("compPeer BuildLocalReport: %v", err)
	}
	attachTestRelayPeer(t, gwSvc, "comp", "comp-node-1", *compRep.Capability, compRep, peerServiceRPCHandler(compPeer))

	if _, err := gwSvc.CreateLocationOnHost(t.Context(), "comp", mux.Location{}, "ambig"); !errors.Is(err, ErrInvalidInput) || !strings.Contains(err.Error(), "multiple active Clients") {
		t.Fatalf("composite ambiguous create = %v, want ErrInvalidInput with disambiguation hint", err)
	}
	compCreated, err := gwSvc.CreateLocationOnHost(t.Context(), "comp", mux.Location{}, "tmux::gamma")
	if err != nil {
		t.Fatalf("composite explicit create failed: %v", err)
	}
	if !strings.HasPrefix(compCreated.Instance, "comp::tmux::") || compCreated.Session != "gamma" {
		t.Fatalf("unexpected composite created location: %+v", compCreated)
	}

	// 6. Direct CreateLocation with remote parent routes cleanly instead of rejecting as read-only.
	// Use a parent with composite prefix comp::tmux:: (empty SessionID for top-level on comp).
	viaDirect, err := gwSvc.CreateLocation(t.Context(), mux.Location{Instance: "comp::tmux::"}, "delta")
	if err != nil {
		t.Fatalf("CreateLocation(remote parent) failed: %v", err)
	}
	if !strings.HasPrefix(viaDirect.Instance, "comp::tmux::") || viaDirect.Session != "delta" {
		t.Fatalf("unexpected direct remote CreateLocation: %+v", viaDirect)
	}

	// 7. localOnly service rejects remote location creation.
	localOnlySvc := New(Options{
		LocalOnly: true,
		Mux:       mux.New("none"),
		LoadConfig: func() (config.Config, error) {
			return config.Config{NodeID: "local-only", Hosts: []config.Host{{Name: "sshbox", Transport: "ssh sshbox"}}}, nil
		},
	})
	if _, err := localOnlySvc.CreateLocationOnHost(t.Context(), "sshbox", mux.Location{}, "nope"); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("localOnly CreateLocationOnHost = %v, want ErrInvalidInput", err)
	}
}

func TestLegacyRelayFallbackForTernRex(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("AX_CONFIG", filepath.Join(t.TempDir(), "config.toml"))

	gwSvc := New(Options{
		Mux: mux.New("none"),
		LoadConfig: func() (config.Config, error) {
			return config.Config{NodeID: "gw-1", Mux: "none"}, nil
		},
		IndexSessions: func(config.Config) []session.Session { return nil },
	})

	var gotMethod string
	var gotReq peerlink.LocationReq
	legacyCap := wire.Capability{
		AxVersion:    "0.9.0",
		WireVersion:  wire.SchemaVersion,
		RexLocations: true, // Note: RemoteLocations/RemoteAXQL/PeerScopes all false/empty
	}
	legacyRep := wire.Report{
		SchemaVersion: wire.SchemaVersion,
		NodeID:        "legacy-rex-node",
		Capability:    &legacyCap,
	}
	attachTestRelayPeer(t, gwSvc, "oldrex", "legacy-rex-node", legacyCap, legacyRep, func(_ context.Context, method string, payload json.RawMessage) (any, error) {
		if method == peerlink.MethodReport {
			return legacyRep, nil
		}
		gotMethod = method
		_ = json.Unmarshal(payload, &gotReq)
		return peerlink.LocationRes{
			Location: peerlink.TargetLocation{
				Instance:  "rex:srv",
				SessionID: "session:1",
				Session:   "work",
				WindowID:  "window:2",
				Window:    "dev",
			},
		}, nil
	})

	loc := mux.Location{Instance: "oldrex::rex:srv", SessionID: "session:1", WindowID: "window:2"}
	if err := gwSvc.ChangeLocationOnHost(t.Context(), "oldrex", "", loc, "rename", "renamed", mux.Location{}); err != nil {
		t.Fatalf("legacy rex rename failed: %v", err)
	}
	if gotMethod != peerlink.MethodRexLocation || gotReq.Verb != "native-rename" || gotReq.Location.Instance != "rex:srv" {
		t.Fatalf("legacy fallback mismatch: method=%q req=%+v", gotMethod, gotReq)
	}
}

func TestSSHServeLocationActionSelfRoutingAndPolicy(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("AX_CONFIG", filepath.Join(t.TempDir(), "config.toml"))

	peerMux := &axqlPlaceTestMux{
		fakeMux: &fakeMux{
			active: true,
			inv: mux.Inventory{
				Scope:    "tmux:ssh-peer",
				Complete: true,
				Windows:  map[string]mux.LocationRecord{},
			},
		},
	}

	var peerPolicy atomic.Pointer[config.PeerPolicyConfig]
	peerPolicy.Store(&config.PeerPolicyConfig{})

	peerSvc := New(Options{
		LocalOnly: true,
		Mux:       peerMux,
		LoadConfig: func() (config.Config, error) {
			cfg := config.Default()
			cfg.NodeID = "ssh-peer-node"
			cfg.Mux = "tmux"
			cfg.PeerPolicy = *peerPolicy.Load()
			return cfg, nil
		},
		IndexSessions: func(config.Config) []session.Session { return nil },
	})

	var fetchNodeID atomic.Value
	fetchNodeID.Store("ssh-peer-node")

	gwSvc := New(Options{
		Mux: mux.New("none"),
		LoadConfig: func() (config.Config, error) {
			cfg := config.Default()
			cfg.NodeID = "gw-node-1"
			cfg.Mux = "none"
			cfg.Hosts = []config.Host{
				{Name: "sshbox", Transport: "ssh sshbox"},
				{Name: "selfbox", Transport: "ssh selfbox"},
			}
			return cfg, nil
		},
		IndexSessions: func(config.Config) []session.Session { return nil },
		FetchPeer: func(ctx context.Context, h config.Host) (wire.Report, error) {
			rep, err := peerSvc.BuildLocalReport(ctx)
			if err != nil {
				return wire.Report{}, err
			}
			if h.Name == "selfbox" {
				rep.NodeID = "gw-node-1"
			} else {
				rep.NodeID = fetchNodeID.Load().(string)
			}
			return rep, nil
		},
	})

	var sshCalls atomic.Int32
	setRemoteHostExecStdinForTest(t, func(ctx context.Context, argv []string, data []byte) ([]byte, error) {
		sshCalls.Add(1)
		if !strings.Contains(argv[len(argv)-1], "'serve' '--location-action'") {
			t.Errorf("unexpected ssh location command: %q", argv)
		}
		var out bytes.Buffer
		if err := peerSvc.ServeLocationAction(ctx, bytes.NewReader(data), &out); err != nil {
			return nil, err
		}
		return out.Bytes(), nil
	})
	defer gwSvc.peers.refreshes.Wait()

	// 1. Self-routing must fail BEFORE invoking SSH action.
	if _, err := gwSvc.CreateLocationOnHost(t.Context(), "selfbox", mux.Location{}, "nope"); !errors.Is(err, ErrInvalidInput) || !strings.Contains(err.Error(), "local node") {
		t.Fatalf("self-routing err = %v, want ErrInvalidInput(local node)", err)
	}
	if sshCalls.Load() != 0 {
		t.Fatalf("self-routing invoked SSH %d times, want 0", sshCalls.Load())
	}

	// 2. Authorized SSH CreateLocationOnHost succeeds and returns host-qualified Location.
	created, err := gwSvc.CreateLocationOnHost(t.Context(), "sshbox", mux.Location{}, "ssh-work")
	if err != nil {
		t.Fatalf("SSH CreateLocationOnHost: %v", err)
	}
	if !strings.HasPrefix(created.Instance, "sshbox::") || created.Session != "ssh-work" || created.SessionID == "" {
		t.Fatalf("unexpected SSH created location: %+v", created)
	}

	// 3. Peer policy enforcement over SSH ServeLocationAction, ServeRunControl, ServeTerminalStart.
	peerPolicy.Store(&config.PeerPolicyConfig{ReadOnly: true})
	if _, err := gwSvc.CreateLocationOnHost(t.Context(), "sshbox", mux.Location{}, "denied"); !errors.Is(err, ErrForbidden) {
		t.Fatalf("SSH peer_policy read_only err = %v, want ErrForbidden", err)
	}
	var dummy bytes.Buffer
	if err := peerSvc.ServeRunControl(t.Context(), strings.NewReader(`{"session_id":"s1","run_id":"r1","action":"stop"}`), &dummy); !errors.Is(err, ErrForbidden) {
		t.Fatalf("ServeRunControl under read_only err = %v, want ErrForbidden", err)
	}
	if err := peerSvc.ServeTerminalStart(t.Context(), strings.NewReader(`{"session_id":"s1"}`), &dummy); !errors.Is(err, ErrForbidden) {
		t.Fatalf("ServeTerminalStart under read_only err = %v, want ErrForbidden", err)
	}

	// 4. Direct ServeLocationAction rejects unknown fields / multi-hop addresses.
	peerPolicy.Store(&config.PeerPolicyConfig{})
	if err := peerSvc.ServeLocationAction(t.Context(), strings.NewReader(`{"unknown":true}`), &dummy); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("ServeLocationAction unknown field err = %v, want ErrInvalidInput", err)
	}
	if err := peerSvc.ServeLocationAction(t.Context(), strings.NewReader(`{"verb":"create","value":"x","location":{"instance":"a::b::c"}}`), &dummy); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("ServeLocationAction multi-hop err = %v, want ErrInvalidInput", err)
	}
}

func TestPeerPolicyCapabilitiesAndScopes(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("AX_CONFIG", filepath.Join(t.TempDir(), "config.toml"))

	svc := New(Options{
		LoadConfig: func() (config.Config, error) {
			cfg := config.Default()
			cfg.PeerPolicy = config.PeerPolicyConfig{
				Scopes:               []string{ScopeMetadataWrite, ScopeLocationWrite, ScopeBatchWrite},
				AllowRemoteLocations: new(false),
			}
			return cfg, nil
		},
	})
	caps, err := svc.PeerPolicyCapabilities()
	if err != nil {
		t.Fatalf("PeerPolicyCapabilities: %v", err)
	}
	want := []string{ScopeRead, ScopeMetadataWrite, ScopeBatchWrite}
	if !slices.Equal(caps.Scopes(), want) {
		t.Fatalf("PeerPolicyCapabilities scopes = %v, want %v", caps.Scopes(), want)
	}
}

func TestLocalGenericLocationCompositePrefixAndCapabilityGating(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("AX_CONFIG", filepath.Join(t.TempDir(), "config.toml"))

	// 1. localGenericLocation prepends reqMux+"::" when backend=="composite" && reqMux!="" && !wrapped
	// even when loc.SessionID=="" and loc.Instance!="".
	compMux := &axqlCompositePlaceTestMux{
		axqlPlaceTestMux: &axqlPlaceTestMux{
			fakeMux: &fakeMux{
				active: true,
				inv: mux.Inventory{
					Scope:    "composite:tmux:1|rex:2",
					Complete: true,
					Windows:  map[string]mux.LocationRecord{},
				},
			},
		},
		members: []string{"tmux", "rex"},
	}
	var peerPolicy atomic.Pointer[config.PeerPolicyConfig]
	peerPolicy.Store(&config.PeerPolicyConfig{})
	compSvc := New(Options{
		LocalOnly: true,
		Mux:       compMux,
		LoadConfig: func() (config.Config, error) {
			cfg := config.Default()
			cfg.NodeID = "comp-prefix-node"
			cfg.Muxes = []string{"tmux", "rex"}
			cfg.PeerPolicy = *peerPolicy.Load()
			return cfg, nil
		},
		IndexSessions: func(config.Config) []session.Session { return nil },
	})

	res, err := compSvc.LocalRelayLocation(t.Context(), peerlink.MethodLocation, peerlink.LocationReq{
		Verb:     "create",
		Mux:      "tmux",
		Value:    "prefixed",
		Location: peerlink.TargetLocation{Instance: "tmux-raw-1"},
	})
	if err != nil {
		t.Fatalf("LocalRelayLocation composite non-empty instance: %v", err)
	}
	if !strings.HasPrefix(res.Location.Instance, "tmux::") || res.Location.Session != "prefixed" {
		t.Fatalf("unexpected composite created location: %+v", res.Location)
	}

	// 2. BuildLocalReport gates TernLocations/RexLocations on ScopeLocationWrite.
	repAllow, err := compSvc.BuildLocalReport(t.Context())
	if err != nil || repAllow.Capability == nil || !repAllow.Capability.RexLocations || !repAllow.Capability.RemoteLocations {
		t.Fatalf("expected RexLocations & RemoteLocations true when allowed: %+v, %v", repAllow.Capability, err)
	}
	peerPolicy.Store(&config.PeerPolicyConfig{AllowRemoteLocations: new(false)})
	repDeny, err := compSvc.BuildLocalReport(t.Context())
	if err != nil || repDeny.Capability == nil || repDeny.Capability.RexLocations || repDeny.Capability.TernLocations || repDeny.Capability.RemoteLocations {
		t.Fatalf("expected RexLocations/TernLocations/RemoteLocations false when location:write denied: %+v, %v", repDeny.Capability, err)
	}

	// 3. applyPeerReportLocked only infers legacy TernLocations/RexLocations RelayActions when !hasModernCaps.
	now := time.Now()
	baseLoc := wire.Location{Mux: "rex", Instance: "rex:srv", SessionID: "session:1", Session: "work", WindowID: "window:1", Window: "dev"}
	modernSnap := &peerSnapshot{ownerKind: "relay"}
	applyPeerReportLocked(modernSnap, "modern", wire.Report{
		SchemaVersion: wire.SchemaVersion,
		NodeID:        "modern-1",
		Locations:     []wire.Location{baseLoc},
		Capability: &wire.Capability{
			RemoteLocations: false,
			RemoteAXQL:      true,
			RexLocations:    true,
			PeerScopes:      []string{ScopeRead},
		},
	}, nil, now)
	if len(modernSnap.locations) != 1 || modernSnap.locations[0].RelayActions {
		t.Fatalf("modern peer with RemoteLocations=false must not infer legacy RelayActions: %+v", modernSnap.locations)
	}
	legacySnap := &peerSnapshot{ownerKind: "relay"}
	applyPeerReportLocked(legacySnap, "legacy", wire.Report{
		SchemaVersion: wire.SchemaVersion,
		NodeID:        "legacy-1",
		Locations:     []wire.Location{baseLoc},
		Capability: &wire.Capability{
			RexLocations: true,
		},
	}, nil, now)
	if len(legacySnap.locations) != 1 || !legacySnap.locations[0].RelayActions {
		t.Fatalf("legacy relay peer with RexLocations=true should infer RelayActions: %+v", legacySnap.locations)
	}
}

func TestDecodeStrictJSONLimitAndRemoteLocationEdgeCases(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("AX_CONFIG", filepath.Join(t.TempDir(), "config.toml"))

	// 1. decodeStrictJSON rejects input exceeding limit even when valid JSON finishes earlier.
	var dst struct {
		A int `json:"a"`
	}
	exact := `{"a":1}`
	if err := decodeStrictJSON(strings.NewReader(exact), int64(len(exact)), &dst); err != nil || dst.A != 1 {
		t.Fatalf("exact limit decodeStrictJSON failed: err=%v dst=%+v", err, dst)
	}
	oversized := exact + " "
	if err := decodeStrictJSON(strings.NewReader(oversized), int64(len(exact)), &dst); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("oversized decodeStrictJSON err = %v, want ErrInvalidInput", err)
	}

	// 2. Empty SSH output is rejected for create and focus (never silently returns nil), while rename allows empty stdout.
	cfg := config.Default()
	cfg.NodeID = "gw-edge-node"
	cfg.Mux = "none"
	cfg.Hosts = []config.Host{{Name: "sshbox", Transport: "ssh sshbox"}}

	gwSvc := New(Options{
		Mux:        mux.New("none"),
		LoadConfig: func() (config.Config, error) { return cfg, nil },
		FetchPeer: func(context.Context, config.Host) (wire.Report, error) {
			return wire.Report{
				SchemaVersion: wire.SchemaVersion,
				NodeID:        "ssh-edge-node",
				Capability: &wire.Capability{
					RemoteLocations: true,
					RemoteAXQL:      true,
					PeerScopes:      AllScopes(),
				},
			}, nil
		},
	})
	defer gwSvc.peers.refreshes.Wait()

	setRemoteHostExecStdinForTest(t, func(context.Context, []string, []byte) ([]byte, error) {
		return []byte{}, nil
	})
	if _, err := gwSvc.CreateLocationOnHost(t.Context(), "sshbox", mux.Location{}, "empty-resp"); err == nil || !strings.Contains(err.Error(), "empty peer response") {
		t.Fatalf("SSH empty create output err = %v, want empty peer response error", err)
	}
	loc := mux.Location{Instance: "sshbox::tmux", SessionID: "$1", WindowID: "@1"}
	if err := gwSvc.ChangeLocationOnHost(t.Context(), "sshbox", "", loc, "focus", "", mux.Location{}); err == nil || !strings.Contains(err.Error(), "empty peer response") {
		t.Fatalf("SSH empty focus output err = %v, want empty peer response error", err)
	}
	if err := gwSvc.ChangeLocationOnHost(t.Context(), "sshbox", "", loc, "rename", "renamed", mux.Location{}); err != nil {
		t.Fatalf("SSH empty rename output should succeed, got %v", err)
	}

	// 3. Peer alias colliding with active local mux name ("tmux"):
	// bare local mux instance "tmux::1" is treated as local when host is explicit "local",
	// whereas double-wrapped "tmux::tmux::1" is still rejected as belonging to remote peer "tmux".
	compMux := &axqlCompositePlaceTestMux{
		axqlPlaceTestMux: &axqlPlaceTestMux{
			fakeMux: &fakeMux{
				active: true,
				inv: mux.Inventory{
					Scope:    "composite:tmux:1|rex:2",
					Complete: true,
					Windows:  map[string]mux.LocationRecord{},
				},
			},
		},
		members: []string{"tmux", "rex"},
	}
	colSvc := New(Options{
		Mux: compMux,
		LoadConfig: func() (config.Config, error) {
			c := config.Default()
			c.NodeID = "col-local-node"
			c.Muxes = []string{"tmux", "rex"}
			c.Hosts = []config.Host{{Name: "tmux", Transport: "ssh tmux-peer"}}
			return c, nil
		},
	})
	created, err := colSvc.CreateLocationOnHost(t.Context(), "local", mux.Location{Instance: "tmux::"}, "local_ws")
	if err != nil || created.Session != "local_ws" {
		t.Fatalf("CreateLocationOnHost(local, tmux::) failed despite local mux collision guard: loc=%+v err=%v", created, err)
	}
	if _, err := colSvc.CreateLocationOnHost(t.Context(), "local", mux.Location{Instance: "tmux::tmux::1"}, "remote_ws"); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("CreateLocationOnHost(local, tmux::tmux::1) err = %v, want ErrInvalidInput", err)
	}
}
