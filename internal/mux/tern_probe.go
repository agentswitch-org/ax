package mux

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
)

// Only discovery is cached. Never remember a focused window or a numeric
// block ID between requests: both can change while the connector is running.
type probedTern struct{ cache probeCache }

var (
	_ Multiplexer     = (*probedTern)(nil)
	_ Inspector       = (*probedTern)(nil)
	_ WindowActions   = (*probedTern)(nil)
	_ WindowRestorer  = (*probedTern)(nil)
	_ AgentPlacer     = (*probedTern)(nil)
	_ PanePlacer      = (*probedTern)(nil)
	_ ParentLauncher  = (*probedTern)(nil)
	_ ScreenReader    = (*probedTern)(nil)
	_ CheckedSender   = (*probedTern)(nil)
	_ locationManager = (*probedTern)(nil)
)

func ternExecutable() string {
	valid := func(path string) bool {
		if !filepath.IsAbs(path) {
			return false
		}
		info, err := os.Stat(path)
		return err == nil && info.Mode().IsRegular() && info.Mode().Perm()&0111 != 0
	}
	if path := os.Getenv("TERN_EXE"); valid(path) {
		return path
	}
	if path, err := exec.LookPath("tern"); err == nil && valid(path) {
		return path
	}
	if home, err := os.UserHomeDir(); err == nil {
		if path := filepath.Join(home, ".local", "bin", "tern"); valid(path) {
			return path
		}
	}
	if path := "/Applications/Tern.app/Contents/MacOS/tern"; valid(path) {
		return path
	}
	return ""
}

func (p *probedTern) socket() string {
	_, socket := p.cache.get(func() (bool, string) {
		if runtime.GOOS == "windows" {
			return false, ""
		}
		dir := os.Getenv("TERN_CONFIG_DIR")
		if dir == "" && runtime.GOOS == "darwin" {
			if home, err := os.UserHomeDir(); err == nil {
				dir = filepath.Join(home, "Library", "Application Support", "Tern")
			}
		}
		for _, path := range []string{os.Getenv("TERN_PANE_SOCKET"), os.Getenv("TERN_DAEMON_SOCKET"), filepath.Join(dir, "daemon.sock")} {
			if filepath.IsAbs(path) && probeUnixSocket(path) && ternExecutable() != "" {
				return true, path
			}
		}
		return false, ""
	})
	return socket
}

func (p *probedTern) Active() bool   { return p.socket() != "" }
func (*probedTern) HasWindows() bool { return true }

func (p *probedTern) windows(ctx context.Context) ([]ternMux, error) {
	windows, _, err := p.inspect(ctx)
	return windows, err
}

func (p *probedTern) inspect(ctx context.Context) ([]ternMux, []byte, error) {
	t := ternMux{socket: p.socket(), exe: ternExecutable()}
	if t.socket == "" || t.exe == "" {
		return nil, nil, errors.New("no local Tern daemon or executable available")
	}
	inst, err := t.instance()
	if err != nil {
		return nil, nil, err
	}
	raw, err := t.output(ctx, "inspect")
	if err != nil {
		return nil, nil, err
	}
	if now, err := t.instance(); err != nil || now != inst {
		return nil, nil, errors.New("Tern daemon changed during inspection")
	}
	var info struct {
		Clients []struct {
			Kind   string
			Window *string
		}
	}
	if json.Unmarshal(raw, &info) != nil || info.Clients == nil {
		return nil, nil, errors.New("invalid Tern client inventory")
	}
	var windows []ternMux
	for _, c := range info.Clients {
		if c.Kind != "window" {
			continue
		}
		if c.Window == nil {
			return nil, nil, errors.New("missing Tern window key")
		}
		t.window = *c.Window
		if !slices.Contains(windows, t) {
			windows = append(windows, t)
		}
	}
	if len(windows) == 0 {
		// With no GUI client the daemon keeps the primary namespace alive.
		return []ternMux{t}, raw, nil
	}
	return windows, raw, nil
}

func (p *probedTern) Inventory() (Inventory, error) { return managedInventory(p) }

func (p *probedTern) nativeInventory() (Inventory, error) {
	windows, err := p.windows(context.Background())
	if err != nil {
		return Inventory{}, err
	}
	return ternWindowsInventory(context.Background(), windows, nil)
}

func ternWindowsInventory(ctx context.Context, windows []ternMux, blocksOnly map[uint64]bool) (Inventory, error) {
	var inv Inventory
	var failed error
	for _, w := range windows {
		next, err := w.inventory(ctx, blocksOnly)
		if err != nil {
			// A window may close between inspect and ls. Keep other live
			// namespaces, but never narrow a journal proof on a failed read.
			if blocksOnly != nil || ctx.Err() != nil {
				return Inventory{}, err
			}
			failed = err
			continue
		}
		if inv.Windows == nil {
			inv = next
			continue
		}
		maps.Copy(inv.Windows, next.Windows)
		inv.Panes = append(inv.Panes, next.Panes...)
		inv.Complete = inv.Complete && next.Complete
		inv.unverifiedPi = inv.unverifiedPi || next.unverifiedPi
	}
	if inv.Windows == nil {
		return Inventory{}, failed
	}
	// Keep history scoped to this daemon as windows open and close. Each
	// Location and pane retains its own window-specific instance.
	inv.Scope = (ternMux{socket: windows[0].socket}).scope()
	inv.Complete = inv.Complete && failed == nil
	return inv, nil
}

func (p *probedTern) Panes() []Pane {
	inv, _ := p.Inventory()
	return inv.Panes
}

func primaryTernWindow(windows []ternMux) (ternMux, error) {
	for _, w := range windows {
		if len(windows) == 1 || w.window == "" {
			return w, nil
		}
	}
	return ternMux{}, errors.New("multiple Tern windows; select a live Location")
}

// The instance includes both the window key and the socket generation. A
// stale reference must fail even if another window has the same numeric IDs.
func (p *probedTern) resolve(ref string) (ternMux, error) {
	if ref != "" && !strings.HasPrefix(ref, "tern:") {
		pane, ok := SessionPane(p.Panes(), ref)
		if !ok {
			return ternMux{}, errors.New("no live Tern Session at the selected Location")
		}
		ref = pane.Location.Instance
	}
	return p.resolveWindow(context.Background(), ref)
}

func (p *probedTern) resolveWindow(ctx context.Context, ref string) (ternMux, error) {
	windows, err := p.windows(ctx)
	if err != nil {
		return ternMux{}, err
	}
	return resolveTernWindow(windows, ref)
}

func resolveTernWindow(windows []ternMux, ref string) (ternMux, error) {
	if ref == "" {
		return primaryTernWindow(windows)
	}
	for _, w := range windows {
		inst, err := w.instance()
		if err != nil {
			return ternMux{}, err
		}
		if ref == inst || strings.HasPrefix(ref, inst+"-") {
			return w, nil
		}
	}
	return ternMux{}, errors.New("Tern window or daemon changed; select the live Location again")
}

func (p *probedTern) Open(dir, title, cmd, agent, target string, focus bool) error {
	windows, err := p.windows(context.Background())
	if err != nil {
		return err
	}
	if target != "" && len(windows) > 1 {
		name := prefixName(target)
		var selected ternMux
		var dst Location
		for _, w := range windows {
			s, err := w.snapshot()
			if err != nil {
				return err
			}
			loc, err := s.named(name)
			if err != nil {
				return err
			}
			if loc.SessionID != "" {
				if dst.SessionID != "" {
					return fmt.Errorf("multiple Tern sessions named %q; select a Location", name)
				}
				selected, dst = w, loc
			}
		}
		if dst.SessionID != "" {
			return selected.openAt(dst, dir, title, cmd, agent, focus)
		}
	}
	w, err := primaryTernWindow(windows)
	if err != nil {
		return err
	}
	return w.Open(dir, title, cmd, agent, target, focus)
}

func (p *probedTern) withWindow(ref string, fn func(ternMux) error) error {
	w, err := p.resolve(ref)
	if err != nil {
		return err
	}
	return fn(w)
}

func (p *probedTern) Focus(id string) error {
	return p.withWindow(id, func(w ternMux) error { return w.Focus(id) })
}

func (p *probedTern) FocusLocation(loc Location) (string, error) {
	w, err := p.resolve(loc.Instance)
	if err != nil {
		return "", err
	}
	return w.FocusLocation(loc)
}

func (p *probedTern) ReadScreen(id string) (string, error) {
	w, err := p.resolve(id)
	if err != nil {
		return "", err
	}
	return w.ReadScreen(id)
}

func (p *probedTern) PaneTail(id string, n int) string {
	w, err := p.resolve(id)
	if err != nil {
		return ""
	}
	return w.PaneTail(id, n)
}

func (p *probedTern) Send(id, text string, enter bool) error {
	return p.SendChecked(id, "", text, enter, nil)
}

func (p *probedTern) SendChecked(id, expected, text string, enter bool, verify PaneVerifier) error {
	return p.withWindow(id, func(w ternMux) error { return w.SendChecked(id, expected, text, enter, verify) })
}

func (p *probedTern) Interrupt(id string) error { return p.InterruptChecked(id, "", nil) }

func (p *probedTern) InterruptChecked(id, expected string, verify PaneVerifier) error {
	return p.withWindow(id, func(w ternMux) error { return w.InterruptChecked(id, expected, verify) })
}

func (p *probedTern) CloseWindow(id string) error { return p.closeChecked(id, "", nil) }

func (p *probedTern) closeChecked(id, expected string, verify PaneVerifier) error {
	return p.withWindow(id, func(w ternMux) error { return w.closeChecked(id, expected, verify) })
}

func (p *probedTern) MoveWindow(id, target string) error {
	return p.withWindow(id, func(w ternMux) error { return w.MoveWindow(id, target) })
}

func (p *probedTern) PlaceAgent(dst Location, a AgentPlacement) (Location, error) {
	loc, _, err := p.PlaceAgentPane(dst, a)
	return loc, err
}

func (p *probedTern) PlaceAgentPane(dst Location, a AgentPlacement) (Location, string, error) {
	w, err := p.resolve(dst.Instance)
	if err != nil {
		return Location{}, "", err
	}
	return w.PlaceAgentPane(dst, a)
}

func (p *probedTern) LaunchInParent(dst Location, a AgentPlacement) error {
	return p.withWindow(dst.Instance, func(w ternMux) error { return w.LaunchInParent(dst, a) })
}

func (p *probedTern) RestoreWindow(loc Location, a AgentPlacement, focus bool) error {
	return p.withWindow(loc.Instance, func(w ternMux) error { return w.RestoreWindow(loc, a, focus) })
}

func (p *probedTern) NewPane(loc Location, cmd string) error {
	return p.withWindow(loc.Instance, func(w ternMux) error { return w.NewPane(loc, cmd) })
}

func (p *probedTern) createLocation(parent Location, name string) (Location, error) {
	w, err := p.resolve(parent.Instance)
	if err != nil {
		return Location{}, err
	}
	return w.createLocation(parent, name)
}

func (p *probedTern) changeLocation(loc Location, verb, value string, dst Location) error {
	return p.withWindow(loc.Instance, func(w ternMux) error { return w.changeLocation(loc, verb, value, dst) })
}
