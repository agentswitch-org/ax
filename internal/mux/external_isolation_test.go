package mux

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"sync"
	"testing"

	"github.com/agentswitch-org/ax/internal/adapter"
	"github.com/agentswitch-org/ax/internal/config"
)

func TestExternalMuxIsolationHelperProcess(t *testing.T) {
	if os.Getenv("AX_EXT_MUX_ISO_HELPER") != "1" {
		return
	}
	name := os.Getenv("AX_EXT_MUX_NAME")
	scope := os.Getenv("AX_EXT_MUX_SCOPE")
	parentName := os.Getenv("AX_EXT_MUX_PARENT")
	childName := os.Getenv("AX_EXT_MUX_CHILD")
	sc := bufio.NewScanner(os.Stdin)
	sc.Buffer(make([]byte, 64*1024), 4<<20)
	enc := json.NewEncoder(os.Stdout)
	for sc.Scan() {
		var req struct {
			ID     int64           `json:"id"`
			Method string          `json:"method"`
			Params json.RawMessage `json:"params"`
		}
		if err := json.Unmarshal(sc.Bytes(), &req); err != nil {
			continue
		}
		switch req.Method {
		case adapter.MethodDescribe:
			_ = enc.Encode(map[string]any{
				"jsonrpc": "2.0", "id": req.ID,
				"result": adapter.DescribeResponse{
					ProtocolVersion: adapter.ProtocolVersion,
					Name:            name,
					Version:         "0.1.0",
					Kinds:           []string{adapter.KindMux},
					Capabilities:    []adapter.Capability{adapter.CapInventory, adapter.CapPlace},
				},
			})
		case adapter.MethodProbe:
			_ = enc.Encode(map[string]any{
				"jsonrpc": "2.0", "id": req.ID,
				"result": adapter.ProbeResponse{Available: true, Product: name, Version: "0.1.0"},
			})
		case adapter.MethodMuxInventory:
			_ = enc.Encode(map[string]any{
				"jsonrpc": "2.0", "id": req.ID,
				"result": adapter.MuxInventoryResponse{
					Scope:      scope,
					Complete:   true,
					ParentName: parentName,
					ChildName:  childName,
					Origin:     adapter.MuxLocation{Instance: scope, SessionID: "s1", Session: parentName, WindowID: "w1", Window: childName},
				},
			})
		default:
			_ = enc.Encode(map[string]any{
				"jsonrpc": "2.0", "id": req.ID,
				"error": map[string]any{"code": -32601, "message": fmt.Sprintf("unknown method %s", req.Method)},
			})
		}
	}
	os.Exit(0)
}

func TestConfigDrivenMuxDiscoveryConcurrentIsolation(t *testing.T) {
	t.Cleanup(func() {
		adapter.CloseAll()
		ClearConfiguredAdapters()
	})
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	enabled := true
	globalAdapter := config.Adapter{
		Name:      "globalmux",
		Kind:      adapter.KindMux,
		Exec:      []string{exe, "-test.run=^TestExternalMuxIsolationHelperProcess$"},
		Enabled:   &enabled,
		Env:       map[string]string{"AX_EXT_MUX_ISO_HELPER": "1", "AX_EXT_MUX_NAME": "globalmux", "AX_EXT_MUX_SCOPE": "globalmux:g", "AX_EXT_MUX_PARENT": "global-parent", "AX_EXT_MUX_CHILD": "global-child"},
		TimeoutMS: 5000,
	}
	SetConfiguredAdapters([]config.Adapter{globalAdapter})

	cfgA := config.Config{
		Mux: "sharedmux",
		Adapters: []config.Adapter{{
			Name:      "sharedmux",
			Kind:      adapter.KindMux,
			Exec:      []string{exe, "-test.run=^TestExternalMuxIsolationHelperProcess$"},
			Enabled:   &enabled,
			Env:       map[string]string{"AX_EXT_MUX_ISO_HELPER": "1", "AX_EXT_MUX_NAME": "sharedmux", "AX_EXT_MUX_SCOPE": "sharedmux:alpha", "AX_EXT_MUX_PARENT": "roomA", "AX_EXT_MUX_CHILD": "tileA"},
			TimeoutMS: 5000,
		}},
	}
	cfgB := config.Config{
		Mux: "sharedmux",
		Adapters: []config.Adapter{{
			Name:      "sharedmux",
			Kind:      adapter.KindMux,
			Exec:      []string{exe, "-test.run=^TestExternalMuxIsolationHelperProcess$", "-test.count=1"},
			Enabled:   &enabled,
			Env:       map[string]string{"AX_EXT_MUX_ISO_HELPER": "1", "AX_EXT_MUX_NAME": "sharedmux", "AX_EXT_MUX_SCOPE": "sharedmux:beta", "AX_EXT_MUX_PARENT": "roomB", "AX_EXT_MUX_CHILD": "tileB"},
			TimeoutMS: 5000,
		}},
	}
	cfgEmpty := config.Config{Mux: "sharedmux"}

	// Auto expansion stays scoped to each config's adapters without leaking globals.
	expA := expandAutoMuxesForConfig([]string{"all"}, &cfgA)
	if !slices.Contains(expA, "sharedmux") || slices.Contains(expA, "globalmux") {
		t.Fatalf("expandAutoMuxesForConfig(cfgA) = %v, want sharedmux only", expA)
	}
	expEmpty := expandAutoMuxesForConfig([]string{"all"}, &cfgEmpty)
	if slices.Contains(expEmpty, "sharedmux") || slices.Contains(expEmpty, "globalmux") {
		t.Fatalf("expandAutoMuxesForConfig(cfgEmpty) leaked adapters: %v", expEmpty)
	}

	var wg sync.WaitGroup
	errCh := make(chan error, 32)
	check := func(cfg config.Config, wantScope, wantParent, wantChild string) {
		defer wg.Done()
		for range 4 {
			m := ProbeForInventory(NewForConfig(cfg), cfg)
			if got := BackendName(m, cfg); got != "sharedmux" {
				errCh <- fmt.Errorf("BackendName = %q, want sharedmux", got)
				return
			}
			inv, err := m.(Inspector).Inventory()
			if err != nil {
				errCh <- fmt.Errorf("Inventory(%s): %w", wantScope, err)
				return
			}
			if inv.Scope != wantScope {
				errCh <- fmt.Errorf("Scope = %q, want %q", inv.Scope, wantScope)
				return
			}
			ctrl := ControlsFor(m, cfg, "sharedmux")
			if ctrl.ParentName != wantParent || ctrl.ChildName != wantChild || !ctrl.Restore {
				errCh <- fmt.Errorf("ControlsFor(%s) = %+v, want %s/%s", wantScope, ctrl, wantParent, wantChild)
				return
			}
		}
	}

	for range 3 {
		wg.Add(3)
		go check(cfgA, "sharedmux:alpha", "roomA", "tileA")
		go check(cfgB, "sharedmux:beta", "roomB", "tileB")
		go func() {
			defer wg.Done()
			for range 4 {
				m := NewForConfig(cfgEmpty)
				if _, isExt := m.(*externalMux); isExt {
					errCh <- fmt.Errorf("cfgEmpty unexpectedly resolved external mux")
					return
				}
				if ctrl := ControlsFor(m, cfgEmpty, "sharedmux"); ctrl != (LocationControls{}) {
					errCh <- fmt.Errorf("cfgEmpty leaked sharedmux controls: %+v", ctrl)
					return
				}
				if ctrl := ControlsFor(m, cfgEmpty, "globalmux"); ctrl != (LocationControls{}) {
					errCh <- fmt.Errorf("cfgEmpty leaked globalmux controls: %+v", ctrl)
					return
				}
			}
		}()
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}

	// Global configured adapter state must remain untouched by config-scoped calls.
	if got := EffectiveName("globalmux"); got != "globalmux" {
		t.Fatalf("global EffectiveName(globalmux) = %q, want globalmux", got)
	}
	if _, ok := lookupMuxAdapter("sharedmux"); ok {
		t.Fatal("config-scoped mux leaked sharedmux into global configured adapters")
	}
	if ctrl := Controls("sharedmux"); ctrl != (LocationControls{}) {
		t.Fatalf("config-scoped mux leaked sharedmux controls globally: %+v", ctrl)
	}
}
