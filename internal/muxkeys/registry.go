package muxkeys

import (
	"os"
	"slices"
	"sync"
)

// Backend describes a multiplexer keybinding adapter registered with muxkeys.
// Keeping backends behind this registry keeps muxkeys decoupled from core mux
// adapters and lets new muxes (such as Rex) register keybind import/export
// independently.
type Backend struct {
	Name        string
	Available   func() bool
	Read        func() (History, error)
	Apply       func(History) error
	Launcher    func() error
	FormatChord func(Chord) (string, bool)
}

var (
	backendMu    sync.RWMutex
	backendOrder []string
	backends     = map[string]Backend{}
)

// RegisterBackend registers or replaces a mux keybinding backend by name.
func RegisterBackend(b Backend) {
	if b.Name == "" {
		return
	}
	backendMu.Lock()
	defer backendMu.Unlock()
	if _, exists := backends[b.Name]; !exists {
		backendOrder = append(backendOrder, b.Name)
	}
	backends[b.Name] = b
}

// LookupBackend returns the registered keybinding backend for name.
func LookupBackend(name string) (Backend, bool) {
	backendMu.RLock()
	defer backendMu.RUnlock()
	b, ok := backends[name]
	return b, ok
}

// SupportedBackends returns the registered keybinding backend names in order.
func SupportedBackends() []string {
	backendMu.RLock()
	defer backendMu.RUnlock()
	return slices.Clone(backendOrder)
}

func fileAvailable(pathFn func() (string, error)) func() bool {
	return func() bool {
		if p, err := pathFn(); err == nil {
			_, err = os.Stat(p)
			return err == nil
		}
		return false
	}
}

func init() {
	tmuxConfAvail := fileAvailable(tmuxConfPath)
	RegisterBackend(Backend{
		Name: "tmux",
		Available: func() bool {
			if os.Getenv("TMUX") != "" {
				return true
			}
			if _, err := os.Stat(filepathJoinSafe(historyDir(), "tmux-current")); err == nil {
				return true
			}
			return tmuxConfAvail()
		},
		Read:        ReadTmux,
		Apply:       func(h History) error { return ApplyTmux(h, false) },
		Launcher:    TmuxLauncher,
		FormatChord: FormatTmuxChord,
	})
	RegisterBackend(Backend{
		Name: "herdr", Available: fileAvailable(herdrPathErr), Read: ReadHerdr,
		Apply:       func(h History) error { return ApplyHerdr(h, false) },
		Launcher:    func() error { return ApplyHerdr(History{}, true) },
		FormatChord: FormatHerdrChord,
	})
	RegisterBackend(Backend{
		Name: "herdr-app", Available: fileAvailable(desktopPath), Read: ReadDesktop,
		Apply:       func(h History) error { return applyDesktop(h, false) },
		Launcher:    func() error { return applyDesktop(History{}, true) },
		FormatChord: FormatDesktopChord,
	})
	RegisterBackend(Backend{
		Name: "zellij", Available: fileAvailable(zellijPath), Read: ReadZellij,
		Apply:       func(h History) error { return ApplyZellij(h, false) },
		Launcher:    func() error { return ApplyZellij(History{}, true) },
		FormatChord: FormatZellijChord,
	})
	RegisterBackend(Backend{
		Name: "tern", Available: ternAvailable, Read: readTern,
		Apply:       func(h History) error { return applyTern(h, false) },
		Launcher:    func() error { return applyTern(History{}, true) },
		FormatChord: formatTernChord,
	})
	RegisterBackend(Backend{
		Name: "rex", Available: rexAvailable, Read: readRex,
		Apply:       func(h History) error { return applyRex(h, false) },
		Launcher:    func() error { return applyRex(History{}, true) },
		FormatChord: formatRexChord,
	})
}
