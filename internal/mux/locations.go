package mux

import (
	"cmp"
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"github.com/agentswitch-org/ax/internal/axdir"
	"github.com/agentswitch-org/ax/internal/axlog"
	"github.com/agentswitch-org/ax/internal/config"
)

type Location struct {
	Instance  string
	SessionID string
	Session   string
	WindowID  string
	Window    string
}

// IsTarget distinguishes a concrete parent/child address from a parent or filter.
func (l Location) IsTarget() bool { return l.SessionID != "" && l.WindowID != "" }

// DisplayName uses the native label, falling back to the ID for unnamed
// locations. Neither a mux name nor an ID should inject terminal controls.
func (l Location) DisplayName() string {
	name := cmp.Or(l.Session, l.SessionID)
	if l.IsTarget() {
		name = cmp.Or(l.Window, l.WindowID)
	}
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, name)
}

func (l Location) DisplayPath() string {
	child := l.DisplayName()
	if !l.IsTarget() {
		return child
	}
	l.WindowID = ""
	return l.DisplayName() + " / " + child
}

func (l Location) ParentKey() string { return l.Instance + "\x00" + l.SessionID }
func (l Location) Key() string       { return l.ParentKey() + "\x00" + l.WindowID }

type LocationRecord struct {
	Location
	Agents []string `json:",omitempty"`
	Latest []string `json:",omitempty"`
	Dirs   []string `json:",omitempty"`
}

type Inventory struct {
	completeTmux bool // authoritative list-panes -a; partial placement updates cannot prove a link disappeared
	Complete     bool // authoritative full mux snapshot; allows auto-pruning empty closed Locations
	Origin       Location
	OriginPane   string // exact source terminal, not the temporary picker pane
	Scope        string
	Windows      map[string]LocationRecord
	Panes        []Pane
	LiveSessions map[string]Pane
}

type Inspector interface {
	Inventory() (Inventory, error)
}

type WindowActions interface {
	// FocusLocation returns the ID of the pane entered, if known.
	FocusLocation(Location) (string, error)
	NewPane(Location, string) error
}

func (i *Inventory) add(l Location, agent string) {
	if agent != "" && !l.IsTarget() {
		return
	}
	key := l.Key()
	r := i.Windows[key]
	r.Location = l
	if agent != "" && !slices.Contains(r.Agents, agent) {
		r.Agents = append(r.Agents, agent)
	}
	if agent != "" && !slices.Contains(r.Latest, agent) {
		r.Latest = append(r.Latest, agent)
	}
	i.Windows[key] = r
}

func (i *Inventory) Associate(p Pane, agent string) {
	if p.Location.IsTarget() {
		i.add(p.Location, agent)
	}
}

func (i *Inventory) Disassociate(p Pane, agent string) {
	if !p.Location.IsTarget() || agent == "" || i.Windows == nil {
		return
	}
	key := p.Location.Key()
	r, ok := i.Windows[key]
	if !ok {
		return
	}
	r.Agents = slices.DeleteFunc(r.Agents, func(a string) bool { return a == agent })
	r.Latest = slices.DeleteFunc(r.Latest, func(a string) bool { return a == agent })
	i.Windows[key] = r
}

func locationHistoryPath(scope string) string {
	return filepath.Join(axdir.State("locations"), fmt.Sprintf("%x", sha256.Sum256([]byte(scope))))
}

func EditLocationHistory(scope string, edit func(map[string]LocationRecord) bool) (map[string]LocationRecord, error) {
	path := locationHistoryPath(scope)
	var records map[string]LocationRecord
	err := axdir.WithLock(path+".lock", func() error {
		records = map[string]LocationRecord{}
		if err := axdir.ReadJSON(path+".json", &records); err != nil && !os.IsNotExist(err) {
			return err
		}
		if records == nil {
			return fmt.Errorf("invalid location history")
		}
		if edit != nil && edit(records) {
			if err := axdir.WriteJSON(path+".json", records); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return records, nil
}

func RememberLocations(inv Inventory) (map[string]LocationRecord, error) {
	persisted, err := EditLocationHistory(inv.Scope, func(records map[string]LocationRecord) bool {
		changed := inv.completeTmux && followMovedWindows(records, inv.Windows)
		observed := map[string]bool{}
		for _, row := range inv.Windows {
			for _, agent := range row.Latest {
				observed[agent] = true
			}
		}
		for k, record := range records {
			before := len(record.Latest)
			record.Latest = slices.DeleteFunc(record.Latest, func(id string) bool {
				return observed[id] && !slices.Contains(inv.Windows[k].Latest, id)
			})
			if len(record.Latest) != before {
				records[k] = record
				changed = true
			}
		}
		for k, next := range inv.Windows {
			r, ok := records[k]
			hasSessions := len(r.Agents) > 0 || len(r.Latest) > 0 || len(next.Agents) > 0 || len(next.Latest) > 0
			if inv.Complete && !hasSessions {
				// Live empty containers come directly from the mux; do not
				// pollute persisted closed-Location history with plain shells.
				if ok {
					delete(records, k)
					changed = true
				}
				continue
			}
			before := len(r.Agents)
			for _, id := range next.Agents {
				if !slices.Contains(r.Agents, id) {
					r.Agents = append(r.Agents, id)
				}
			}
			dirsChanged := len(next.Dirs) > 0 && !slices.Equal(r.Dirs, next.Dirs)
			if dirsChanged {
				r.Dirs = next.Dirs
			}
			oldLatest := len(r.Latest)
			for _, id := range next.Latest {
				if !slices.Contains(r.Latest, id) {
					r.Latest = append(r.Latest, id)
				}
			}
			if !ok || r.Location != next.Location || before != len(r.Agents) || oldLatest != len(r.Latest) || dirsChanged {
				r.Location = next.Location
				records[k] = r
				changed = true
			}
		}
		if inv.Complete {
			keepParents := map[string]bool{}
			for k, r := range records {
				if len(r.Agents) > 0 || len(r.Latest) > 0 {
					parent := r.Location
					parent.WindowID = ""
					keepParents[parent.Key()] = true
				} else if _, live := inv.Windows[k]; live {
					parent := r.Location
					parent.WindowID = ""
					keepParents[parent.Key()] = true
				}
			}
			for k, r := range records {
				if len(r.Agents) == 0 && len(r.Latest) == 0 && !keepParents[k] {
					delete(records, k)
					changed = true
				}
			}
		}
		return changed
	})
	if err != nil {
		return nil, err
	}
	merged := make(map[string]LocationRecord, len(persisted)+len(inv.Windows))
	for k, r := range persisted {
		merged[k] = r
	}
	for k, next := range inv.Windows {
		if _, ok := merged[k]; !ok {
			merged[k] = next
		}
	}
	return merged, nil
}

// tmux keeps @window when moving it to another session. Do not manufacture a
// closed copy at the old address. Follow only an unambiguous surviving link
// on the same server; a name match on a different server is not evidence.
func followMovedWindows(records, windows map[string]LocationRecord) bool {
	type window struct{ instance, id string }
	current := map[window]string{}
	for k, r := range windows {
		w := window{r.Instance, r.WindowID}
		if _, ok := current[w]; ok {
			current[w] = ""
		} else {
			current[w] = k
		}
	}
	changed := false
	for k, r := range records {
		if _, ok := windows[k]; ok || r.Instance == "" || !r.IsTarget() {
			continue
		}
		dst := current[window{r.Instance, r.WindowID}]
		if dst == "" {
			continue
		}
		next := records[dst]
		next.Location = windows[dst].Location
		next.Agents = unionIDs(next.Agents, r.Agents)
		next.Latest = unionIDs(next.Latest, r.Latest)
		records[dst] = next
		delete(records, k)
		changed = true
	}
	return changed
}

func unionIDs(current, extra []string) []string {
	for _, id := range extra {
		if !slices.Contains(current, id) {
			current = append(current, id)
		}
	}
	return current
}

func ChangeLocation(backend Multiplexer, loc Location, verb, value string, dest Location) error {
	manager, ok := backend.(locationManager)
	if !ok {
		return fmt.Errorf("%T does not support editing locations", backend)
	}
	return manager.changeLocation(loc, verb, value, dest)
}

type locationManager interface {
	createLocation(Location, string) (Location, error)
	changeLocation(Location, string, string, Location) error
}

type LocationControls struct {
	ParentName, ChildName                                    string
	Reorder, Swap, Restore, DirectoryRecovery, NamedParentID bool
}

func (c LocationControls) NewPathLabel() string {
	return "New " + c.ParentName + " / " + c.ChildName + "…"
}

func Controls(backend string) LocationControls {
	switch backend {
	case "herdr-app":
		return LocationControls{ParentName: "space", ChildName: "tab", Reorder: true, Restore: true}
	case "herdr":
		return LocationControls{ParentName: "workspace", ChildName: "tab", Reorder: true, Restore: true}
	case "zellij":
		return LocationControls{ParentName: "Zellij session", ChildName: "tab", Reorder: true, NamedParentID: true}
	case "tmux":
		return LocationControls{ParentName: "tmux session", ChildName: "window", Swap: true, Restore: true, DirectoryRecovery: true}
	case "composite":
		return LocationControls{ParentName: "workspace", ChildName: "target", Restore: true}
	default:
		if ctrl, ok := externalLocationControls(backend); ok {
			return ctrl
		}
		return LocationControls{}
	}
}

func (tmux) changeLocation(loc Location, verb, value string, dest Location) error {
	if loc.SessionID == "" {
		return fmt.Errorf("missing tmux session ID")
	}
	target := loc.SessionID
	if loc.WindowID != "" {
		target += ":" + loc.WindowID
	}
	switch verb {
	case "rename":
		cmd := "rename-session"
		if loc.WindowID != "" {
			cmd = "rename-window"
		}
		return runTmux(cmd, "-t", target, "--", tmuxLiteralName(value))
	case "close":
		if loc.WindowID == "" {
			return runTmux("kill-session", "-t", target)
		}
		return runTmux("unlink-window", "-k", "-t", target)
	case "move":
		if loc.WindowID == "" || dest.SessionID == "" {
			return fmt.Errorf("missing tmux move source or destination")
		}
		return runTmux("move-window", "-d", "-s", target, "-t", dest.SessionID+":")
	case "swap":
		if loc.WindowID == "" || dest.SessionID == "" || dest.WindowID == "" {
			return fmt.Errorf("missing tmux swap source or destination")
		}
		return runTmux("swap-window", "-d", "-s", target, "-t", dest.SessionID+":"+dest.WindowID)
	}
	return fmt.Errorf("unsupported tmux location action %q", verb)
}

func (zellij) changeLocation(loc Location, verb, value string, _ Location) error {
	if loc.Session == "" {
		return fmt.Errorf("missing Zellij session name")
	}
	var args []string
	switch verb {
	case "rename":
		if loc.WindowID == "" {
			args = []string{"action", "rename-session", "--", value}
		} else {
			args = []string{"action", "rename-tab-by-id", "--", loc.WindowID, value}
		}
	case "close":
		if loc.WindowID == "" {
			_, err := zellijOutput("", "kill-session", "--", loc.Session)
			return err
		}
		args = []string{"action", "close-tab-by-id", loc.WindowID}
	case "left", "right":
		if loc.WindowID == "" {
			return fmt.Errorf("select a Zellij tab to reorder")
		}
		args = []string{"action", "move-tab", "--tab-id", loc.WindowID, verb}
	default:
		return fmt.Errorf("unsupported location action %q", verb)
	}
	_, err := zellijOutput(loc.Session, args...)
	return err
}

func locationScope(backend string) string {
	if backend == "herdr" {
		return currentHerdr().scope()
	}
	if backend == "herdr-app" {
		return "herdr-app:" + cmp.Or(os.Getenv("HC_SOCKET"), os.Getenv("HERDR_APP_HOME"))
	}
	if backend == "zellij" {
		return backend + ":" + os.Getenv("ZELLIJ_SOCKET_DIR")
	}
	socket := os.Getenv("TMUX")
	for range 2 {
		if n := strings.LastIndexByte(socket, ','); n >= 0 {
			socket = socket[:n]
		}
	}
	return backend + ":" + socket
}

// Finalize runs harness-layer pane identification (if registered) and indexes
// panes into the inventory's Windows map.
func (i *Inventory) Finalize(panes []Pane, names map[string]bool, harnesses []config.Harness) {
	for index, p := range panes {
		if p.SessionID == "" {
			panes[index].SessionID = paneSessionID(p, names, true)
		}
	}
	IdentifyPanes(panes, harnesses)
	i.indexPanes(panes)
}

func (i *Inventory) indexPanes(panes []Pane) {
	i.Panes = panes
	for _, p := range panes {
		i.Associate(p, p.SessionID)
		if p.SessionID == "" && p.Tag != "" && p.Location.WindowID != "" {
			key := p.Location.Key()
			r := i.Windows[key]
			if !slices.Contains(r.Agents, p.Tag) {
				r.Agents = append(r.Agents, p.Tag)
				i.Windows[key] = r
			}
		}
	}
}

const tmuxLocationFormat = "#{pid}:#{start_time}\t#{session_id}\t#{session_name}\t#{window_id}\t#{window_name}"

func rememberPane(backend, owner, pane, agent string) {
	if agent == "" || pane == "" {
		return
	}
	loc, err := paneLocation(backend, owner, pane)
	if err == nil {
		inv := Inventory{Scope: locationScope(backend), Windows: map[string]LocationRecord{}}
		inv.add(loc, agent)
		_, err = RememberLocations(inv)
	}
	if err != nil {
		axlog.Printf("record pane location: %v", err)
	}
}

type paneTracker interface {
	currentPane() string
	rememberCurrent(string, int) error
}

func (tmux) currentPane() string    { return os.Getenv("TMUX_PANE") }
func (desktop) currentPane() string { return os.Getenv("HC_TERMINAL_ID") }
func (zellij) currentPane() string {
	owner, pane := os.Getenv("ZELLIJ_SESSION_NAME"), os.Getenv("ZELLIJ_PANE_ID")
	if owner == "" || pane == "" {
		return ""
	}
	return owner + "/terminal_" + strings.TrimPrefix(pane, "terminal_")
}

func RememberCurrentPane(agent string, execPID int) {
	m := New("")
	if t, ok := m.(paneTracker); ok && m.Active() && agent != "" {
		if err := t.rememberCurrent(agent, execPID); err != nil {
			axlog.Printf("record pane identity: %v", err)
		}
	}
}

func (t tmux) rememberCurrent(agent string, _ int) error {
	rememberPane("tmux", "", t.currentPane(), agent)
	return nil
}

func (zellij) rememberCurrent(agent string, _ int) error {
	rememberPane("zellij", os.Getenv("ZELLIJ_SESSION_NAME"), strings.TrimPrefix(os.Getenv("ZELLIJ_PANE_ID"), "terminal_"), agent)
	return nil
}

func (h herdr) rememberCurrent(agent string, _ int) error {
	pane := h.currentPane()
	if pane == "" {
		return nil
	}
	err := h.tag(pane, agent)
	rememberPane("herdr", "", pane, agent)
	return err
}

func paneLocation(backend, owner, pane string) (Location, error) {
	if backend == "herdr" {
		h := currentHerdr()
		snap, err := h.snapshot()
		if err != nil {
			return Location{}, err
		}
		for _, p := range snap.Panes {
			if p.ID == pane {
				loc := Location{Instance: h.socket, SessionID: p.Workspace, WindowID: p.Tab}
				if record, ok := h.locations(snap).Windows[loc.Key()]; ok {
					return record.Location, nil
				}
				break
			}
		}
		return Location{}, fmt.Errorf("Herdr pane %s no longer exists", pane)
	}
	if backend == "tmux" {
		data, err := tmuxOutput("display-message", "-p", "-t", pane, tmuxLocationFormat)
		if err != nil {
			return Location{}, err
		}
		return parseTmuxLocation(data)
	} else {
		rows, err := zellijPanes(owner)
		if err != nil {
			return Location{}, err
		}
		for _, p := range rows {
			if !p.Plugin && strconv.Itoa(p.ID) == strings.TrimPrefix(pane, "terminal_") {
				return zellijLocation(owner, p), nil
			}
		}
	}
	return Location{}, fmt.Errorf("pane %s no longer exists", pane)
}

func zellijLocation(name string, p zellijPane) Location {
	return Location{SessionID: name, Session: name, WindowID: strconv.Itoa(p.TabID), Window: p.TabName}
}
