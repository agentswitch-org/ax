package mux

import (
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/agentswitch-org/ax/internal/broker"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/live"
)

var (
	errViewerChanged = errors.New("managed Session or viewer changed; refresh and select it again")
	// ErrResumeNotManaged reports that a stopped resume command is not a
	// supervised interactive harness launch, so callers should use the legacy
	// window path without claiming a managed popup error.
	ErrResumeNotManaged = errors.New("resume command is not an interactive managed launch")
)

func sameViewerRun(info, now broker.Info) bool {
	return now.ID == info.ID && now.RunID == info.RunID && now.Harness != "" && now.Harness == info.Harness &&
		now.PID == info.PID && now.Started.Equal(info.Started)
}

// PopupPeer verifies the selected peer run and maps each live SSH popup
// source to whether it is viewing that run. Missing sources are unknown.
type PopupPeer func() (map[string]bool, error)

// VisitManagedPopup routes by the picker terminal, never by the selected
// Session's preferred Target. A native tmux popup can itself be inside a GUI
// terminal. Once a launcher claims the visit, even an error is final.
func VisitManagedPopup(m Multiplexer, id, run string, host config.Host, verifyPeer PopupPeer) (bool, error) {
	if handled, err := VisitTmuxManaged(m, id, run, host, verifyPeer); handled {
		return true, err
	}
	if handled, err := VisitTernManaged(m, id, run, host, verifyPeer); handled {
		return true, err
	}
	return VisitRexManaged(m, id, run, host, verifyPeer)
}

// VisitManagedPopupResume verifies the invoking popup launcher (tmux, Tern, or
// Rex) before invoking start() at most once, then lands the new supervised run
// in a verified idle zsh split or a new window/tab inside the calling parent.
func VisitManagedPopupResume(m Multiplexer, start func() (broker.Info, error)) (bool, broker.Info, error) {
	if handled, info, err := visitTmuxManagedResume(m, start); handled {
		return true, info, err
	}
	if handled, info, err := visitTernManagedResume(m, start); handled {
		return true, info, err
	}
	return visitRexManagedResume(m, start)
}

// A launcher opens a connection, never a second harness or a resumable ID.
// The new terminal must join exactly the run selected in the picker.
func managedPopupCommand(id, run string, host config.Host, verifyPeer PopupPeer) (*popupVisit, error) {
	if run == "" {
		return nil, errViewerChanged
	}
	if host.Name == "" {
		bin, err := os.Executable()
		if err != nil {
			return nil, err
		}
		owner, ok := broker.Lookup(id)
		if !ok || owner.RunID != run {
			return nil, errViewerChanged
		}
		return &popupVisit{argv: []string{bin, "__ax_view", id, run}, owner: owner, id: id, run: run}, nil
	}
	fields, ssh, err := host.TransportFields(true)
	if err != nil {
		return nil, err
	}
	if !ssh {
		return nil, errors.New("managed popup visits require a direct SSH transport")
	}
	bin, err := exec.LookPath(fields[0])
	if err != nil {
		return nil, err
	}
	fields[0], err = filepath.Abs(bin)
	if err != nil {
		return nil, err
	}
	words := host.AXWords("__ax_view", id, run)
	if pin, ok := remoteAttachIdentity(words, host, id); !ok || pin != run || verifyPeer == nil {
		return nil, errViewerChanged
	}
	sources, err := verifyPeer()
	if err != nil {
		return nil, err
	}
	// Aliases may share the exact same SSH transport. A new connection
	// gets its own nonce even if the launch ID and generation also match.
	endpoint := RemoteEndpointTag(host)
	scope := sha256.Sum256([]byte(host.Name + "\x00" + endpoint))
	var nonce [16]byte
	rand.Read(nonce[:])
	source := hex.EncodeToString(scope[:16]) + hex.EncodeToString(nonce[:])
	argv := append(fields, host.AXWords("__ax_view", id, run, source)...)
	return &popupVisit{argv: argv, host: host, id: id, run: run, endpoint: endpoint, peer: verifyPeer, source: source, sources: sources, seen: make(map[int]string)}, nil
}

// A native Target can exist before its direct child joins the broker.
func waitManagedClient(owner broker.Info, pid int) error {
	deadline := time.Now().Add(2 * time.Second)
	for {
		now, ok := broker.Lookup(owner.ID)
		if !ok || !sameViewerRun(owner, now) || time.Now().After(deadline) {
			return errViewerChanged
		}
		if slices.Contains(now.Clients, pid) {
			return nil
		}
		time.Sleep(30 * time.Millisecond)
	}
}

// A composite takes one broker snapshot after collecting its native panes.
// Never join by the launch ID: /new can change the owner of every viewer.
type nativeInspector interface {
	nativeInventory() (Inventory, error)
}

type configNativeInspector interface {
	nativeInventoryWithConfig(cfg config.Config) (Inventory, error)
}

// InventoryWith inspects m using the caller's config and broker snapshot
// provider when supported so one observation avoids duplicate config loads
// and supervisor sweeps.
func InventoryWith(m Inspector, cfg config.Config, runs func() []broker.Info) (Inventory, error) {
	if runs == nil {
		runs = broker.List
	}
	if cfg.Harnesses != nil {
		if ci, ok := m.(configNativeInspector); ok {
			inv, err := ci.nativeInventoryWithConfig(cfg)
			if len(inv.Panes) != 0 && broker.Available() {
				inv.bindViewers(runs())
			}
			return inv, err
		}
	}
	if ni, ok := m.(nativeInspector); ok {
		return managedInventoryWith(ni, runs)
	}
	return m.Inventory()
}

func managedInventory(m nativeInspector) (Inventory, error) {
	return managedInventoryWith(m, broker.List)
}

func managedInventoryWith(m nativeInspector, runs func() []broker.Info) (Inventory, error) {
	inv, err := m.nativeInventory()
	if len(inv.Panes) != 0 && broker.Available() {
		inv.bindViewers(runs())
	}
	return inv, err
}

// TmuxRootPID is the pane's direct child, not the foreground PID, which
// changes when a shell runs a command.
func (p Pane) TmuxRootPID() int { return p.rootPID }

// CheckTmuxViewers compares controlling devices, not just the current
// foreground command. A viewer can join through a wrapper or after exec
// without changing any of the native pane identifiers.
func CheckTmuxViewers(ctx context.Context, roots []int) error {
	clients, err := broker.PhysicalViewers(ctx)
	if err != nil || len(clients) == 0 {
		return err
	}
	ttys := make(map[int64]bool, len(clients))
	for _, pid := range clients {
		proc := viewerProcess(pid)
		if proc.tty == 0 {
			return errViewerChanged
		}
		ttys[proc.tty] = true
	}
	for _, root := range roots {
		if tty := viewerProcess(root).tty; tty == 0 || ttys[tty] {
			return errViewerChanged
		}
	}
	return nil
}

type viewer struct {
	owner *broker.Info
	pid   int
}

// A terminal can run a viewer through a shell or other wrapper. Walk up
// from verified clients only, stopping at the PTY boundary. In particular,
// a nested mux's viewers do not belong to its outer terminal.
func (i *Inventory) bindViewers(infos []broker.Info) {
	var byPID map[int]viewer
	var byPane map[string]viewer
	for n := range infos {
		owner := &infos[n]
		if owner.ID == "" || owner.RunID == "" || owner.Harness == "" || strings.Contains(owner.ID, "/") {
			continue
		}
		for _, pid := range owner.Clients {
			if pid <= 1 || pid == owner.PID {
				continue
			}
			v := viewer{owner, pid}
			if id := i.walkViewer(pid, func(root int) { addViewer(&byPID, root, v) }); id != "" {
				addViewer(&byPane, id, v)
			}
		}
	}
	for n := range i.Panes {
		p := &i.Panes[n]
		if p.Dead || !p.Location.IsTarget() || p.ID == "" || p.Endpoint != "" || strings.Contains(p.Tag, "/") || strings.Contains(p.SessionID, "/") {
			continue
		}
		v := byPID[cmp.Or(p.PID, p.rootPID)]
		if native, found := byPane[p.ID]; found {
			v = native
		}
		if v.owner == nil {
			// A saved launch tag or resurrected command must never become
			// a fallback route when the actual viewer is gone or unverified.
			if !p.SessionVerified && (strings.Contains(p.Start, "__ax_run") || strings.Contains(p.Start, "__ax_view")) {
				i.unlinkViewer(p)
				p.Agent, p.Tag, p.SessionID = "", "", ""
			}
			continue
		}
		if p.SessionID != v.owner.ID {
			i.unlinkViewer(p)
		}
		p.Managed, p.SessionVerified = true, true
		p.PID, p.Agent, p.SessionID = v.pid, v.owner.Harness, v.owner.ID
		p.Cmd, p.Start = "ax", ""
		p.Cwd = cmp.Or(v.owner.Dir, p.Cwd)
		p.Locator = cmp.Or(p.Locator, p.ID)
		p.fgRejected, p.unverifiedStart = false, false
		i.RecordPaneBinding(*p, p.SessionID, p.Agent, false, time.Time{})
		if i.LiveSessions == nil {
			i.LiveSessions = map[string]Pane{}
		}
		if preferViewer(i.Origin, i.OriginPane, *p, i.LiveSessions[p.SessionID]) {
			i.LiveSessions[p.SessionID] = *p
		}
	}
}

func addViewer[K comparable](index *map[K]viewer, key K, v viewer) {
	if *index == nil {
		*index = make(map[K]viewer)
	}
	if prev, ok := (*index)[key]; ok && prev != v {
		v = viewer{} // conflicting clients, not a unique foreground binding
	}
	(*index)[key] = v
}

func (i *Inventory) unlinkViewer(p *Pane) {
	old := cmp.Or(p.SessionID, p.Tag)
	if old == "" {
		return
	}
	i.Disassociate(*p, old)
	// Another split can still be displaying the previous conversation.
	for n := range i.Panes {
		q := &i.Panes[n]
		if q != p && q.SessionID == old && q.Location.Key() == p.Location.Key() {
			i.Associate(*q, old)
			break
		}
	}
}

func preferViewer(origin Location, pane string, next, current Pane) bool {
	rank := func(p Pane) int {
		switch {
		case !p.Managed:
			return 0
		case p.ID == pane && p.Location.Key() == origin.Key():
			return 4
		case p.Location.Key() == origin.Key():
			return 3
		case p.Location.ParentKey() == origin.ParentKey():
			return 2
		}
		return 1
	}
	return rank(next) > rank(current)
}

func (i *Inventory) walkViewer(pid int, visit func(int)) string {
	root, proc := pid, viewerProcess(pid)
	for range 16 {
		visit(root)
		if proc.parent <= 1 || proc.tty == 0 {
			break
		}
		parent := viewerProcess(proc.parent)
		if parent.tty != proc.tty {
			return i.terminalPane(root, proc.parent)
		}
		root, proc = proc.parent, parent
	}
	return ""
}

// Zellij and the reference WezTerm adapter expose no foreground PID. Read
// the native identity from the terminal root spawned by the matching server,
// not the viewer's inherited mux variables, title or command string.
func (i *Inventory) terminalPane(root, server int) string {
	// Desktop adapters report the terminal application, not its shell.
	// A shared GUI process cannot disambiguate multiple windows.
	var desktopID string
	for _, p := range i.Panes {
		if p.PID != server || p.Dead || !p.Location.IsTarget() {
			continue
		}
		scope := i.Scope
		if owner, _, ok := unwrapComposite(p.ID); ok {
			scope = i.memberScopes[owner]
		}
		if strings.HasPrefix(scope, "desktop:") {
			if desktopID != "" {
				return ""
			}
			desktopID = p.ID
		}
	}
	if desktopID != "" || len(i.memberScopes) == 0 && !strings.HasPrefix(i.Scope, "zellij:") && !strings.HasPrefix(i.Scope, "wezterm:") {
		return desktopID
	}
	path := live.ProcessExePath(server)
	var scope, id, sid, pane string
	switch filepath.Base(path) {
	case "zellij":
		sid, pane = terminalIdentity(root, "ZELLIJ_SESSION_ID", "ZELLIJ_PANE_ID")
		if sid == "" || !isDigits(pane) || !zellijServer(path, server, sid) {
			return ""
		}
		scope, id = locationScope("zellij"), "terminal_"+pane
	case "wezterm-gui", "wezterm-mux-server":
		socket, pane := terminalIdentity(root, "WEZTERM_UNIX_SOCKET", "WEZTERM_PANE")
		if !filepath.IsAbs(socket) || !isDigits(pane) {
			return ""
		}
		scope, id = "wezterm:"+socket, pane
	default:
		return ""
	}
	for _, p := range i.Panes {
		owner, raw, wrapped := unwrapComposite(p.ID)
		if p.Dead || !p.Location.IsTarget() || wrapped && i.memberScopes[owner] != scope || !wrapped && i.Scope != scope {
			continue
		}
		if strings.HasPrefix(scope, "wezterm:") {
			if raw == id {
				return p.ID
			}
		} else if raw == p.Location.SessionID+"/"+id {
			if zellijTerminalCurrent(context.Background(), path, sid, p, id) && viewerProcess(root).parent == server {
				return p.ID
			}
		}
	}
	return ""
}

func zellijServer(path string, pid int, sid string) bool {
	bin, err := exec.LookPath("zellij")
	if err != nil {
		return false
	}
	cli, err := os.Stat(bin)
	server, statErr := os.Stat(path)
	argv := live.ProcessArgv(pid)
	return err == nil && statErr == nil && os.SameFile(cli, server) && len(argv) >= 3 && argv[1] == "--server" && filepath.Base(argv[2]) == sid
}

func terminalEnv(data []byte, session, pane string) (string, string) {
	var sid, id string
	for item := range bytes.SplitSeq(data, []byte{0}) {
		key, value, ok := bytes.Cut(item, []byte{'='})
		if !ok {
			continue
		}
		switch string(key) {
		case session:
			sid = string(value)
		case pane:
			id = string(value)
		}
	}
	return sid, id
}

type viewerProc struct {
	parent     int
	tty        int64
	foreground bool
	tpgid      int
	uid        int
}
