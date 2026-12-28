package mux

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/agentswitch-org/ax/internal/adapter"
	"github.com/agentswitch-org/ax/internal/axlog"
	"github.com/agentswitch-org/ax/internal/config"
)

// Factory creates a Multiplexer backend registered under a custom name.
type Factory func() Multiplexer

var (
	factoryMu       sync.RWMutex
	factories       = map[string]Factory{}
	factoryOrder    []string
	extAdaptersMu   sync.RWMutex
	extAdaptersSet  bool
	extAdaptersList []config.Adapter
	extControlsMu   sync.RWMutex
	extControls     = map[string]LocationControls{}
)

// RegisterFactory registers a custom in-process multiplexer backend factory.
func RegisterFactory(name string, fn Factory) {
	name = strings.TrimSpace(name)
	if name == "" || fn == nil {
		return
	}
	factoryMu.Lock()
	defer factoryMu.Unlock()
	if _, exists := factories[name]; !exists {
		factoryOrder = append(factoryOrder, name)
	}
	factories[name] = fn
}

func lookupFactory(name string) Factory {
	factoryMu.RLock()
	fn := factories[name]
	factoryMu.RUnlock()
	return fn
}

// BuiltinNames returns the built-in multiplexer backend names in display order.
func BuiltinNames() []string {
	factoryMu.RLock()
	extra := slices.Clone(factoryOrder)
	factoryMu.RUnlock()
	out := []string{"tmux", "zellij", "herdr", "herdr-app", "tern", "rex", "none"}
	for _, name := range extra {
		if !slices.Contains(out, name) {
			out = append(out, name)
		}
	}
	return out
}

// SetConfiguredAdapters caches the active config's adapter definitions so mux
// resolution avoids re-reading config.toml on hot paths.
func SetConfiguredAdapters(adapters []config.Adapter) {
	extAdaptersMu.Lock()
	extAdaptersSet = true
	extAdaptersList = config.CloneAdapters(adapters)
	extAdaptersMu.Unlock()
}

// ClearConfiguredAdapters resets the cached adapter list (for tests).
func ClearConfiguredAdapters() {
	extAdaptersMu.Lock()
	extAdaptersSet = false
	extAdaptersList = nil
	extAdaptersMu.Unlock()
	extControlsMu.Lock()
	clear(extControls)
	extControlsMu.Unlock()
}

func resolveMuxAdapter(name string, cfg *config.Config) (config.Adapter, bool) {
	if cfg != nil {
		a, ok := cfg.AdapterByName(adapter.KindMux, name)
		if !ok {
			return config.Adapter{}, false
		}
		return a.Clone(), true
	}
	return lookupMuxAdapter(name)
}

func lookupMuxAdapter(name string) (config.Adapter, bool) {
	extAdaptersMu.RLock()
	set := extAdaptersSet
	list := extAdaptersList
	extAdaptersMu.RUnlock()
	if set {
		for _, a := range list {
			if a.IsEnabled() && a.Kind == adapter.KindMux && a.Name == name {
				return a.Clone(), true
			}
		}
		return config.Adapter{}, false
	}
	cfg, err := config.Load()
	if err != nil {
		return config.Adapter{}, false
	}
	return cfg.AdapterByName(adapter.KindMux, name)
}

func externalLocationControls(backend string) (LocationControls, bool) {
	extControlsMu.RLock()
	ctrl, ok := extControls[backend]
	extControlsMu.RUnlock()
	if ok {
		return ctrl, true
	}
	if _, ok := lookupMuxAdapter(backend); ok {
		return defaultExternalLocationControls(), true
	}
	return LocationControls{}, false
}

func defaultExternalLocationControls() LocationControls {
	return LocationControls{
		ParentName: "parent Location",
		ChildName:  "child Location",
		Restore:    true,
	}
}

func findExternalMuxMember(m Multiplexer, backend string) *externalMux {
	switch cur := m.(type) {
	case *externalMux:
		if cur.adapter.Name == backend {
			return cur
		}
	case *compositeMux:
		for _, member := range cur.members {
			if ext, ok := member.backend.(*externalMux); ok && ext.adapter.Name == backend {
				return ext
			}
		}
	}
	return nil
}

// externalMux drives an explicitly configured [[adapter]] kind = "mux" plugin
// over AX's versioned JSON-RPC 2.0 stdio protocol.
type externalMux struct {
	adapter config.Adapter
	client  *adapter.Client
	cfg     config.Config
	hasCfg  bool

	controlsMu  sync.RWMutex
	controlsSet bool
	controls    LocationControls
}

var (
	_ Multiplexer     = (*externalMux)(nil)
	_ Inspector       = (*externalMux)(nil)
	_ WindowActions   = (*externalMux)(nil)
	_ AgentPlacer     = (*externalMux)(nil)
	_ WindowRestorer  = (*externalMux)(nil)
	_ ScreenReader    = (*externalMux)(nil)
	_ locationManager = (*externalMux)(nil)
)

func newExternalMux(a config.Adapter, cfg *config.Config) *externalMux {
	a = a.Clone()
	em := &externalMux{
		adapter: a,
		client: adapter.GetClient(adapter.Spec{
			Name:    a.Name,
			Exec:    a.Exec,
			Env:     a.Env,
			Timeout: time.Duration(a.TimeoutMS) * time.Millisecond,
		}),
	}
	if cfg != nil {
		em.cfg = config.Config{
			Harnesses: slices.Clone(cfg.Harnesses),
			Adapters:  config.CloneAdapters(cfg.Adapters),
		}
		em.hasCfg = true
	}
	return em
}

func (e *externalMux) locationControls() LocationControls {
	e.controlsMu.RLock()
	ctrl, set := e.controls, e.controlsSet
	e.controlsMu.RUnlock()
	if set {
		return ctrl
	}
	return defaultExternalLocationControls()
}

func (e *externalMux) hasCap(want adapter.Capability) bool {
	desc, err := e.client.Describe(context.Background())
	if err != nil {
		return false
	}
	return slices.Contains(desc.Capabilities, want)
}

func (e *externalMux) Active() bool {
	var resp adapter.ProbeResponse
	if err := e.client.Call(context.Background(), adapter.MethodProbe, nil, &resp); err != nil {
		axlog.Printf("Client adapter %q probe: %v", e.adapter.Name, err)
		return false
	}
	return resp.Available
}

func (e *externalMux) HasWindows() bool {
	desc, err := e.client.Describe(context.Background())
	if err != nil {
		return true
	}
	return slices.Contains(desc.Capabilities, adapter.CapOpen) ||
		slices.Contains(desc.Capabilities, adapter.CapInventory) ||
		slices.Contains(desc.Capabilities, adapter.CapLocations)
}

func (e *externalMux) Open(dir, title, cmd, sessionID, target string, focus bool) error {
	if strings.TrimSpace(cmd) == "" {
		return fmt.Errorf("refusing to open empty command in %s for session %s", e.adapter.Name, sessionID)
	}
	return e.client.Call(context.Background(), adapter.MethodMuxOpen, adapter.MuxOpenRequest{
		Dir:       dir,
		Title:     title,
		Command:   cmd,
		SessionID: sessionID,
		Target:    target,
		Focus:     focus,
	}, nil)
}

func (e *externalMux) Inventory() (Inventory, error) { return managedInventory(e) }

func (e *externalMux) nativeInventory() (Inventory, error) {
	var resp adapter.MuxInventoryResponse
	if err := e.client.Call(context.Background(), adapter.MethodMuxInventory, nil, &resp); err != nil {
		return Inventory{}, err
	}
	ctrl := LocationControls{
		ParentName: cmp.Or(resp.ParentName, "parent Location"),
		ChildName:  cmp.Or(resp.ChildName, "child Location"),
		Restore:    e.hasCap(adapter.CapPlace),
	}
	e.controlsMu.Lock()
	e.controls = ctrl
	e.controlsSet = true
	e.controlsMu.Unlock()
	if !e.hasCfg {
		extControlsMu.Lock()
		extControls[e.adapter.Name] = ctrl
		extControlsMu.Unlock()
	}

	inv := Inventory{
		Complete:   resp.Complete,
		Origin:     fromAdapterLoc(resp.Origin),
		OriginPane: resp.OriginPane,
		Scope:      cmp.Or(resp.Scope, e.adapter.Name+":"),
		Windows:    map[string]LocationRecord{},
	}
	for _, l := range resp.Locations {
		loc := fromAdapterLoc(l)
		if loc.SessionID != "" || loc.WindowID != "" {
			inv.add(loc, "")
		}
	}
	panes := make([]Pane, 0, len(resp.Panes))
	for _, p := range resp.Panes {
		loc := fromAdapterLoc(p.Location)
		if loc.SessionID != "" || loc.WindowID != "" {
			inv.add(loc, "")
		}
		panes = append(panes, Pane{
			Location:       loc,
			ID:             p.ID,
			Window:         p.Window,
			Locator:        p.Locator,
			Tag:            p.Tag,
			Cmd:            p.Cmd,
			Cwd:            p.Cwd,
			PID:            p.PID,
			Start:          p.Start,
			Agent:          p.Agent,
			AgentName:      p.AgentName,
			AgentStatus:    p.AgentStatus,
			CompletedTurns: uint64(max(0, p.CompletedTurns)),
			StatusAt:       p.StatusAt,
			OutputAt:       p.OutputAt,
		})
	}
	if e.hasCfg {
		inv.FinalizeForConfig(panes, e.cfg)
	} else {
		cfg, _ := config.Load()
		inv.Finalize(panes, cfg.HarnessNames(), cfg.Harnesses)
	}
	return inv, nil
}

func (e *externalMux) Panes() []Pane {
	inv, err := e.Inventory()
	if err != nil {
		axlog.Printf("Client adapter %q inventory: %v", e.adapter.Name, err)
		return nil
	}
	return inv.Panes
}

func (e *externalMux) Focus(window string) error {
	return e.client.Call(context.Background(), adapter.MethodMuxFocus, adapter.MuxFocusRequest{
		Target: window,
	}, nil)
}

func (e *externalMux) FocusLocation(loc Location) (string, error) {
	var resp adapter.MuxFocusResponse
	err := e.client.Call(context.Background(), adapter.MethodMuxFocus, adapter.MuxFocusRequest{
		Location: toAdapterLoc(loc),
	}, &resp)
	return resp.PaneID, err
}

func (e *externalMux) NewPane(loc Location, cmd string) error {
	_, err := e.PlaceAgent(loc, AgentPlacement{Command: cmd})
	return err
}

func (e *externalMux) PlaceAgent(dst Location, req AgentPlacement) (Location, error) {
	var resp adapter.MuxPlaceResponse
	err := e.client.Call(context.Background(), adapter.MethodMuxPlace, adapter.MuxPlaceRequest{
		Destination: toAdapterLoc(dst),
		Agent:       req.Agent,
		Pane:        req.Pane,
		Title:       req.Title,
		Dir:         req.Dir,
		Command:     req.Command,
		ExactTitle:  req.ExactTitle,
	}, &resp)
	if err != nil {
		return Location{}, err
	}
	return fromAdapterLoc(resp.Location), nil
}

func (e *externalMux) RestoreWindow(saved Location, req AgentPlacement, focus bool) error {
	placed, err := e.PlaceAgent(saved, req)
	if err != nil {
		return err
	}
	if focus {
		if placed.IsTarget() || placed.SessionID != "" {
			_, err = e.FocusLocation(placed)
			return err
		}
		if saved.IsTarget() || saved.SessionID != "" {
			_, err = e.FocusLocation(saved)
			return err
		}
	}
	return nil
}

func (e *externalMux) resolveChecked(sessionID, expectedSessionID string, verify PaneVerifier) (Pane, error) {
	inv, err := e.Inventory()
	if err != nil {
		return Pane{}, err
	}
	p, ok := SessionPane(inv.Panes, sessionID)
	if !ok {
		return Pane{}, fmt.Errorf("session %q not open in %s", cmp.Or(expectedSessionID, sessionID), e.adapter.Name)
	}
	if isInteractiveShell(p.Cmd) {
		return Pane{}, fmt.Errorf("session %q: pane foreground is a shell (%s), not the harness; refusing to type into it", cmp.Or(expectedSessionID, sessionID), p.Cmd)
	}
	effectiveExpected := effectiveExpectedSessionID(p, sessionID, expectedSessionID)
	harnessNames := loadHarnessNamesForSend()
	if e.hasCfg {
		harnessNames = e.cfg.HarnessNames()
	}
	if err := verifyPaneOwner(p, effectiveExpected, harnessNames, verify); err != nil {
		return Pane{}, err
	}
	return p, nil
}

func (e *externalMux) Send(sessionID, text string, enter bool) error {
	return e.SendChecked(sessionID, "", text, enter, nil)
}

func (e *externalMux) SendVerified(target, expectedSessionID, text string, enter bool) error {
	return e.SendChecked(target, expectedSessionID, text, enter, nil)
}

func (e *externalMux) SendChecked(sessionID, expectedSessionID, text string, enter bool, verify PaneVerifier) error {
	p, err := e.resolveChecked(sessionID, expectedSessionID, verify)
	if err != nil {
		return err
	}
	return e.client.Call(context.Background(), adapter.MethodMuxSend, adapter.MuxSendRequest{
		Target: p.Target(),
		Text:   text,
		Enter:  enter,
	}, nil)
}

func (e *externalMux) Interrupt(sessionID string) error {
	return e.InterruptChecked(sessionID, "", nil)
}

func (e *externalMux) InterruptVerified(target, expectedSessionID string) error {
	return e.InterruptChecked(target, expectedSessionID, nil)
}

func (e *externalMux) InterruptChecked(sessionID, expectedSessionID string, verify PaneVerifier) error {
	p, err := e.resolveChecked(sessionID, expectedSessionID, verify)
	if err != nil {
		return err
	}
	return e.client.Call(context.Background(), adapter.MethodMuxSend, adapter.MuxSendRequest{
		Target: p.Target(),
		Text:   "\x03",
		Enter:  false,
	}, nil)
}

func (e *externalMux) ReadScreen(target string) (string, error) {
	var resp adapter.MuxReadScreenResponse
	if err := e.client.Call(context.Background(), adapter.MethodMuxReadScreen, adapter.MuxReadScreenRequest{
		Target: target,
	}, &resp); err != nil {
		return "", err
	}
	return resp.Text, nil
}

func (e *externalMux) PaneTail(sessionID string, lines int) string {
	p, ok := SessionPane(e.Panes(), sessionID)
	if !ok {
		return ""
	}
	text, err := e.ReadScreen(p.Target())
	if err != nil {
		return ""
	}
	if lines <= 0 {
		return text
	}
	parts := strings.Split(text, "\n")
	if len(parts) <= lines {
		return text
	}
	return strings.Join(parts[len(parts)-lines:], "\n")
}

func (e *externalMux) MoveWindow(sessionID, target string) error {
	p, ok := SessionPane(e.Panes(), sessionID)
	if !ok {
		return fmt.Errorf("no window running %s", sessionID)
	}
	return e.changeLocation(p.Location, "move", target, Location{SessionID: target, Session: target})
}

func (e *externalMux) CloseWindow(sessionID string) error {
	p, ok := SessionPane(e.Panes(), sessionID)
	if !ok {
		return fmt.Errorf("no window running %s", sessionID)
	}
	return e.client.Call(context.Background(), adapter.MethodMuxClose, adapter.MuxCloseRequest{
		Target: p.Target(),
	}, nil)
}

func (e *externalMux) createLocation(parent Location, name string) (Location, error) {
	var resp adapter.MuxLocation
	if err := e.client.Call(context.Background(), adapter.MethodMuxCreateLocation, adapter.MuxCreateLocationRequest{
		Parent: toAdapterLoc(parent),
		Name:   name,
	}, &resp); err != nil {
		return Location{}, err
	}
	return fromAdapterLoc(resp), nil
}

func (e *externalMux) changeLocation(loc Location, verb, value string, dest Location) error {
	return e.client.Call(context.Background(), adapter.MethodMuxChangeLocation, adapter.MuxChangeLocationRequest{
		Location:    toAdapterLoc(loc),
		Verb:        verb,
		Value:       value,
		Destination: toAdapterLoc(dest),
	}, nil)
}

func toAdapterLoc(l Location) adapter.MuxLocation {
	return adapter.MuxLocation{
		Instance:  l.Instance,
		SessionID: l.SessionID,
		Session:   l.Session,
		WindowID:  l.WindowID,
		Window:    l.Window,
	}
}

func fromAdapterLoc(l adapter.MuxLocation) Location {
	return Location{
		Instance:  l.Instance,
		SessionID: l.SessionID,
		Session:   l.Session,
		WindowID:  l.WindowID,
		Window:    l.Window,
	}
}
