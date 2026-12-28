package mux

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/agentswitch-org/ax/internal/adapter"
	"github.com/agentswitch-org/ax/internal/config"
)

const probeTTL = 5 * time.Second

type probeCache struct {
	mu      sync.Mutex
	checked time.Time
	ok      bool
	detail  string
}

func (p *probeCache) get(fn func() (bool, string)) (bool, string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.checked.IsZero() && time.Since(p.checked) < probeTTL {
		return p.ok, p.detail
	}
	ok, detail := fn()
	p.ok = ok
	p.detail = detail
	p.checked = time.Now()
	return ok, detail
}

// ExpandAutoMuxes expands "auto" / "all" entries into all built-in local
// multiplexers (putting the detected host mux first as the default target)
// plus any discovered external ax-mux-* plugins.
func ExpandAutoMuxes(names []string) []string {
	return expandAutoMuxesForConfig(names, nil)
}

func expandAutoMuxesForConfig(names []string, cfg *config.Config) []string {
	var out []string
	seen := map[string]bool{}
	add := func(n string) {
		n = strings.TrimSpace(n)
		if n == "" || n == "none" || seen[n] {
			return
		}
		seen[n] = true
		out = append(out, n)
	}
	for _, raw := range names {
		raw = strings.TrimSpace(raw)
		switch strings.ToLower(raw) {
		case "":
			continue
		case "auto", "all":
			if host := DetectedName(); host != "" && host != "none" {
				add(host)
			}
			for _, b := range []string{"tmux", "herdr", "herdr-app", "zellij", "tern", "rex"} {
				add(b)
			}
			for _, name := range enabledMuxAdapterNames(cfg) {
				add(name)
			}
		default:
			add(effectiveNameForConfig(raw, runtime.GOOS, cfg))
		}
	}
	return out
}

func enabledMuxAdapterNames(cfg *config.Config) []string {
	var list []config.Adapter
	if cfg != nil {
		list = cfg.Adapters
	} else {
		extAdaptersMu.RLock()
		set := extAdaptersSet
		list = extAdaptersList
		extAdaptersMu.RUnlock()
		if !set {
			if loaded, err := config.Load(); err == nil {
				list = loaded.Adapters
			}
		}
	}
	var out []string
	for _, a := range list {
		if a.IsEnabled() && a.Kind == adapter.KindMux && strings.TrimSpace(a.Name) != "" {
			out = append(out, strings.TrimSpace(a.Name))
		}
	}
	return out
}

func hasAutoMuxToken(names []string) bool {
	for _, n := range names {
		switch strings.ToLower(strings.TrimSpace(n)) {
		case "auto", "all":
			return true
		}
	}
	return false
}

// ActiveMembers returns the names of currently active backends for m.
func ActiveMembers(m Multiplexer, cfg config.Config) []string {
	if m == nil {
		return nil
	}
	if comp, ok := m.(interface{ ActiveMembers() []string }); ok {
		return comp.ActiveMembers()
	}
	if !m.Active() {
		return nil
	}
	if name := BackendName(m, cfg); name != "" && name != "none" {
		return []string{name}
	}
	return nil
}

func BackendName(m Multiplexer, cfg config.Config) string {
	switch backend := m.(type) {
	case *compositeMux:
		return "composite"
	case tmux, *probedTmux, *bootstrapTmux:
		return "tmux"
	case herdr, *probedHerdr:
		return "herdr"
	case desktop, *probedDesktop:
		return "herdr-app"
	case zellij, *probedZellij:
		return "zellij"
	case ternMux, *probedTern:
		return "tern"
	case rexMux:
		return "rex"
	case *externalMux:
		return backend.adapter.Name
	case none:
		return "none"
	default:
		return EffectiveMuxName(cfg)
	}
}

// ProbeForInventory returns a Multiplexer suitable for read-only local
// inventory discovery (for example `ax list --json` invoked over non-interactive
// SSH or `ax serve` started outside a mux terminal where $TMUX, $ZELLIJ, and
// $HERDR_SOCKET are unset). Already-active backends, explicit `mux = "none"`,
// and non-builtin test doubles are returned unchanged.
func ProbeForInventory(m Multiplexer, cfg config.Config) Multiplexer {
	if m == nil || m.Active() || (len(cfg.Muxes) == 0 && strings.EqualFold(strings.TrimSpace(cfg.Mux), "none")) {
		return m
	}
	switch m.(type) {
	case rexMux:
		// An unavailable caller is not permission to select another mux.
		return m
	case tmux, zellij, herdr, desktop, ternMux:
	default:
		return m
	}
	if name := strings.TrimSpace(cfg.Mux); len(cfg.Muxes) > 0 || name != "" && name != "auto" {
		if p := probeBackendForConfig(EffectiveMuxName(cfg), &cfg); p.Active() {
			return p
		}
		return m
	}
	comp := newCompositeForConfig(expandAutoMuxesForConfig([]string{"all"}, &cfg), &cfg)
	if c, ok := comp.(*compositeMux); ok {
		active := c.ActiveMembers()
		switch len(active) {
		case 0:
			return m
		case 1:
			return probeBackendForConfig(active[0], &cfg)
		default:
			return c
		}
	}
	if comp.Active() {
		return comp
	}
	return m
}

// EnsureForLaunch resolves a local multiplexer for headless detached launch or
// resume commands (such as `ax new --detach` over SSH). If no server is running
// yet on a host where tmux is installed and allowed by config, it returns a
// bootstrap tmux adapter that creates a detached session on Open.
func EnsureForLaunch(m Multiplexer, cfg config.Config) Multiplexer {
	if m != nil && m.Active() {
		return m
	}
	if len(cfg.Muxes) == 0 && strings.EqualFold(strings.TrimSpace(cfg.Mux), "none") {
		return m
	}
	probed := ProbeForInventory(m, cfg)
	if probed != nil && probed.Active() {
		return probed
	}
	if runtime.GOOS == "windows" || BackendName(probed, cfg) == "rex" {
		return probed
	}
	tmuxAllowed := false
	if len(cfg.Muxes) == 0 {
		name := strings.ToLower(strings.TrimSpace(cfg.Mux))
		tmuxAllowed = name == "" || name == "tmux" || name == "all" || name == "auto"
	} else {
		for _, entry := range cfg.Muxes {
			name := strings.ToLower(strings.TrimSpace(entry))
			if name == "tmux" || name == "all" || name == "auto" {
				tmuxAllowed = true
				break
			}
		}
	}
	if tmuxAllowed {
		if _, err := exec.LookPath("tmux"); err == nil {
			return &bootstrapTmux{}
		}
	}
	return probed
}

// bootstrapTmux represents an installed local tmux binary that has no running
// server yet; Open will bootstrap a detached session automatically.
type bootstrapTmux struct {
	tmux
}

func (*bootstrapTmux) Active() bool { return true }

func isNoTmuxServerErr(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) && len(exitErr.Stderr) > 0 {
		msg += "\n" + string(exitErr.Stderr)
	}
	return strings.Contains(msg, "no server running on ") ||
		(strings.Contains(msg, "error connecting to ") && strings.Contains(msg, "No such file or directory"))
}

func (b *bootstrapTmux) Inventory() (Inventory, error) { return managedInventory(b) }

func (b *bootstrapTmux) nativeInventory() (Inventory, error) {
	inv, err := b.tmux.nativeInventory()
	if err != nil && isNoTmuxServerErr(err) {
		return Inventory{Scope: locationScope("tmux"), Windows: map[string]LocationRecord{}}, nil
	}
	return inv, err
}

func (b *bootstrapTmux) nativeInventoryWithConfig(cfg config.Config) (Inventory, error) {
	inv, err := b.tmux.nativeInventoryWithConfig(cfg)
	if err != nil && isNoTmuxServerErr(err) {
		return Inventory{Scope: locationScope("tmux"), Windows: map[string]LocationRecord{}}, nil
	}
	return inv, err
}

func (b *bootstrapTmux) Panes() []Pane {
	inv, err := b.Inventory()
	if err != nil {
		return nil
	}
	return inv.Panes
}

// probeBackend wraps a named multiplexer for composite multi-mux mode so that
// running local servers are discovered
// even when ax was launched from a different terminal or outside the mux.
func probeBackend(name string) Multiplexer {
	return probeBackendForConfig(name, nil)
}

func probeBackendForConfig(name string, cfg *config.Config) Multiplexer {
	switch name {
	case "tmux":
		return &probedTmux{}
	case "herdr":
		return &probedHerdr{}
	case "herdr-app":
		return &probedDesktop{}
	case "zellij":
		return &probedZellij{}
	case "tern":
		if ternCaller() {
			// Interactive viewers and popup origins belong to the caller's window.
			return currentTern()
		}
		return &probedTern{}
	default:
		return newMux(name, cfg)
	}
}

// --- probedTmux ---

type probedTmux struct {
	tmux
	cache probeCache
}

func (p *probedTmux) Active() bool {
	if runtime.GOOS == "windows" {
		return false
	}
	if p.tmux.Active() {
		return true
	}
	ok, _ := p.cache.get(func() (bool, string) {
		bin, err := tmuxExecutable()
		if err != nil {
			return false, ""
		}
		ctx, cancel := context.WithTimeout(context.Background(), 400*time.Millisecond)
		defer cancel()
		err = exec.CommandContext(ctx, bin, "-N", "list-sessions", "-F", "#{session_id}").Run()
		return err == nil, ""
	})
	return ok
}

// --- probedHerdr ---

type probedHerdr struct {
	cache probeCache
}

var (
	_ Multiplexer     = (*probedHerdr)(nil)
	_ Inspector       = (*probedHerdr)(nil)
	_ WindowActions   = (*probedHerdr)(nil)
	_ AgentPlacer     = (*probedHerdr)(nil)
	_ SplitRestorer   = (*probedHerdr)(nil)
	_ WindowRestorer  = (*probedHerdr)(nil)
	_ ScreenReader    = (*probedHerdr)(nil)
	_ EndpointOpener  = (*probedHerdr)(nil)
	_ locationManager = (*probedHerdr)(nil)
)

func (p *probedHerdr) resolve() herdr {
	cur := currentHerdr()
	if cur.Active() {
		return cur
	}
	ok, sock := p.cache.get(func() (bool, string) {
		if runtime.GOOS == "windows" {
			return false, ""
		}
		for _, candidate := range herdrSocketCandidates() {
			if probeUnixSocket(candidate) {
				return true, candidate
			}
		}
		return false, ""
	})
	if ok && sock != "" {
		return herdr{socket: sock}
	}
	return cur
}

func (p *probedHerdr) Active() bool {
	if runtime.GOOS == "windows" {
		return false
	}
	h := p.resolve()
	return h.socket != "" && (h.Active() || probeUnixSocket(h.socket))
}

func (p *probedHerdr) HasWindows() bool                    { return true }
func (p *probedHerdr) Panes() []Pane                       { return p.resolve().Panes() }
func (p *probedHerdr) Inventory() (Inventory, error)       { return p.resolve().Inventory() }
func (p *probedHerdr) nativeInventory() (Inventory, error) { return p.resolve().nativeInventory() }
func (p *probedHerdr) Focus(window string) error           { return p.resolve().Focus(window) }
func (p *probedHerdr) Send(id, text string, enter bool) error {
	return p.resolve().Send(id, text, enter)
}
func (p *probedHerdr) SendVerified(target, expectedSessionID, text string, enter bool) error {
	return p.resolve().SendVerified(target, expectedSessionID, text, enter)
}
func (p *probedHerdr) SendChecked(target, expectedSessionID, text string, enter bool, verify PaneVerifier) error {
	return p.resolve().SendChecked(target, expectedSessionID, text, enter, verify)
}
func (p *probedHerdr) Interrupt(id string) error { return p.resolve().Interrupt(id) }
func (p *probedHerdr) InterruptVerified(target, expectedSessionID string) error {
	return p.resolve().InterruptVerified(target, expectedSessionID)
}
func (p *probedHerdr) InterruptChecked(target, expectedSessionID string, verify PaneVerifier) error {
	return p.resolve().InterruptChecked(target, expectedSessionID, verify)
}
func (p *probedHerdr) PaneTail(id string, lines int) string { return p.resolve().PaneTail(id, lines) }
func (p *probedHerdr) MoveWindow(id, target string) error   { return p.resolve().MoveWindow(id, target) }
func (p *probedHerdr) CloseWindow(id string) error          { return p.resolve().CloseWindow(id) }
func (p *probedHerdr) Open(d, t, c, s, tgt string, f bool) error {
	return p.resolve().Open(d, t, c, s, tgt, f)
}
func (p *probedHerdr) OpenWithEndpoint(d, t, c, s, tgt, ep string, f bool) error {
	return p.resolve().OpenWithEndpoint(d, t, c, s, tgt, ep, f)
}
func (p *probedHerdr) ReadScreen(target string) (string, error) {
	return p.resolve().ReadScreen(target)
}
func (p *probedHerdr) FocusLocation(loc Location) (string, error) {
	return p.resolve().FocusLocation(loc)
}
func (p *probedHerdr) NewPane(dst Location, cmd string) error {
	return p.resolve().NewPane(dst, cmd)
}
func (p *probedHerdr) PlaceAgent(dst Location, l AgentPlacement) (Location, error) {
	return p.resolve().PlaceAgent(dst, l)
}
func (p *probedHerdr) RestoreSplit(dst Location, req AgentPlacement) error {
	return p.resolve().RestoreSplit(dst, req)
}
func (p *probedHerdr) RestoreWindow(dst Location, req AgentPlacement, focus bool) error {
	return p.resolve().RestoreWindow(dst, req, focus)
}
func (p *probedHerdr) hasLiveSessionForRestore(agent, harness, wantEndpoint, dir string) (bool, error) {
	return p.resolve().hasLiveSessionForRestore(agent, harness, wantEndpoint, dir)
}
func (p *probedHerdr) createLocation(parent Location, name string) (Location, error) {
	return p.resolve().createLocation(parent, name)
}
func (p *probedHerdr) changeLocation(loc Location, verb, name string, dst Location) error {
	return p.resolve().changeLocation(loc, verb, name, dst)
}

func herdrSocketCandidates() []string {
	var list []string
	add := func(p string) {
		p = strings.TrimSpace(p)
		if p != "" && !slices.Contains(list, p) {
			list = append(list, p)
		}
	}
	add(os.Getenv("HERDR_SOCKET_PATH"))
	if rt := os.Getenv("XDG_RUNTIME_DIR"); rt != "" {
		add(filepath.Join(rt, "herdr.sock"))
		add(filepath.Join(rt, "herdr", "herdr.sock"))
	}
	if st := os.Getenv("XDG_STATE_HOME"); st != "" {
		add(filepath.Join(st, "herdr", "herdr.sock"))
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		add(filepath.Join(home, ".local", "state", "herdr", "herdr.sock"))
		add(filepath.Join(home, ".config", "herdr", "herdr.sock"))
		add(filepath.Join(home, "Library", "Application Support", "herdr", "herdr.sock"))
	}
	add("/tmp/herdr.sock")
	if matches, err := filepath.Glob("/tmp/herdr-*.sock"); err == nil {
		for _, m := range matches {
			add(m)
		}
	}
	return list
}

func probeUnixSocket(path string) bool {
	if path == "" {
		return false
	}
	info, err := os.Stat(path)
	if err != nil || info.Mode()&os.ModeSocket == 0 {
		return false
	}
	if !ownedByCurrentUser(info) {
		return false
	}
	conn, err := net.DialTimeout("unix", path, 150*time.Millisecond)
	if err != nil {
		return false
	}
	_ = conn.Close()
	return true
}

// --- probedDesktop (herdr-app) ---

type probedDesktop struct {
	desktop
	cache probeCache
}

var _ EndpointOpener = (*probedDesktop)(nil)

func (p *probedDesktop) Active() bool {
	if desktopCaller() {
		return true
	}
	ok, _ := p.cache.get(func() (bool, string) {
		if _, err := exec.LookPath("herdr-app"); err != nil {
			return false, ""
		}
		if _, err := exec.LookPath("hc"); err != nil {
			return false, ""
		}
		ctx, cancel := context.WithTimeout(context.Background(), 1200*time.Millisecond)
		defer cancel()
		out, err := desktopCommand(ctx, nil, "herdr-app", "ls")
		if err != nil {
			return false, ""
		}
		var layout struct {
			Spaces []json.RawMessage `json:"spaces"`
		}
		if err := json.Unmarshal(out, &layout); err != nil || layout.Spaces == nil {
			return false, ""
		}
		return true, ""
	})
	return ok
}

// --- probedZellij ---

type probedZellij struct {
	zellij
	cache probeCache
}

var zellijListProbe = func(ctx context.Context) (string, error) {
	if _, err := exec.LookPath("zellij"); err != nil {
		return "", err
	}
	out, err := exec.CommandContext(ctx, "zellij", "list-sessions", "--no-formatting").Output()
	return string(out), err
}

func parseLiveZellijSessions(raw string) []string {
	sessions, _ := parseZellijSessions(raw, false)
	return sessions
}

func (p *probedZellij) Active() bool {
	if runtime.GOOS == "windows" {
		return false
	}
	if p.zellij.Active() {
		return true
	}
	ok, _ := p.cache.get(func() (bool, string) {
		ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
		defer cancel()
		out, err := zellijListProbe(ctx)
		if err != nil {
			return false, ""
		}
		return len(parseLiveZellijSessions(out)) > 0, ""
	})
	return ok
}
