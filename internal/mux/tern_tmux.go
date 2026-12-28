package mux

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/agentswitch-org/ax/internal/axdir"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/shell"
)

// FocusSession visits a live Session from the interactive picker or attach.
// A tmux switch-client cannot bring another terminal's client into Tern
// or Rex. Share the original PTY through a private single-window client.
func FocusSession(m Multiplexer, inv *Inventory, target string) error {
	owner, _, _ := unwrapComposite(target)
	host := tmuxViewerHost(owner)
	if host == "" {
		if owner == "" {
			owner = BackendName(m, config.Config{Mux: "none"})
		}
		if caller := DetectedName(); caller != "" && owner != "none" && caller != owner {
			return fmt.Errorf("no interactive viewer from %s into %s; use the original terminal, or save and exit the agent there, then reselect and resume the same saved Session ID here", caller, owner)
		}
		return m.Focus(target)
	}
	if inv != nil {
		for _, p := range inv.Panes {
			if p.ID == target {
				if p.CodexOpenElsewhere || p.Shell() {
					return errors.New("the tmux Session is no longer available")
				}
				return focusTmuxViewer(m, inv, host, p, ternViewerCondition)
			}
		}
	}
	return errors.New("the selected tmux pane is no longer live")
}

func tmuxViewerHost(owner string) string {
	if owner == "tmux" {
		if host := DetectedName(); host == "tern" || host == "rex" {
			return host
		}
	}
	return ""
}

// FocusLocation visits a live non-Session Target without choosing a new split.
func FocusLocation(m Multiplexer, inv *Inventory, dst Location) (string, error) {
	owner, _, _ := unwrapCompositeLocation(dst)
	if host := tmuxViewerHost(owner); host != "" {
		if inv == nil || !dst.IsTarget() {
			return "", errors.New("refresh the tmux Locations before opening this Location")
		}
		// Only tmux's active pane carries the window layout.
		var active *Pane
		key := dst.Key()
		for i := range inv.Panes {
			p := &inv.Panes[i]
			if !p.Dead && p.Location.Key() == key {
				if active == nil {
					active = p
				}
				if p.WindowLayout != "" {
					active = p
					break
				}
			}
		}
		if active == nil {
			return "", errors.New("the selected tmux Location is no longer live")
		}
		condition := ternTargetViewerCondition
		if host == "rex" {
			condition = func(p Pane) string {
				return "#{&&:#{pane_active}," + ternTargetViewerCondition(p) + "}"
			}
		}
		if err := focusTmuxViewer(m, inv, host, *active, condition); err != nil {
			return "", err
		}
		return active.ID, nil
	}
	windows, ok := m.(WindowActions)
	if !ok {
		return "", errors.New("this Client does not support focusing a Location")
	}
	return windows.FocusLocation(dst)
}

// FocusPane visits a live non-agent pane (shell, editor, tool) from the picker.
func FocusPane(m Multiplexer, inv *Inventory, p Pane) error {
	if p.Dead {
		return errors.New("the selected pane is no longer live")
	}
	owner, _, _ := unwrapComposite(p.ID)
	if host := tmuxViewerHost(owner); host != "" {
		return focusTmuxViewer(m, inv, host, p, ternTargetViewerCondition)
	}
	if target := p.Target(); target != "" {
		return m.Focus(target)
	}
	if p.Location.IsTarget() {
		_, err := FocusLocation(m, inv, p.Location)
		return err
	}
	return errors.New("the selected pane has no focusable Location")
}

func focusTmuxViewer(m Multiplexer, inv *Inventory, host string, p Pane, condition func(Pane) string) error {
	owner, id, _ := unwrapComposite(p.ID)
	_, loc, _ := unwrapCompositeLocation(p.Location)
	if inv == nil || owner != "tmux" || !isValidTmuxID(id, '%') || p.Dead || p.rootPID <= 0 ||
		!isValidTmuxInstance(loc.Instance) || !isValidTmuxID(loc.SessionID, '$') || !isValidTmuxID(loc.WindowID, '@') {
		return errors.New("the tmux pane is no longer available")
	}
	sock, ok := inv.TmuxSocket(p.Location)
	if !ok {
		return errors.New("cannot verify the tmux socket for this Location")
	}
	p.Location, p.ID = loc, id
	if host == "rex" {
		return visitRexTmux(m, inv, sock, p, condition(p))
	}
	t := currentTern()
	if inv.memberScopes["tern"] != t.scope() {
		return errors.New("refresh the Tern and tmux Locations before opening this pane")
	}
	return axdir.WithLock(filepath.Join(axdir.State("locations"), "tern-viewer.lock"), func() error {
		return t.viewTmuxWithCond(sock, p, inv.ternViewerSearchPanes(), condition(p))
	})
}

const ternViewerPrefix = "ax-tern-"

func ternViewerCondition(p Pane) string {
	// The pane's root can be a long-lived shell. Check its foreground
	// command and original tmux tag as well as the server and pane IDs.
	p.Cmd = p.rawCmd
	return fmt.Sprintf("#{&&:%s,#{==:#{pid}:#{start_time} #{pane_id} #{synchronize-panes},%s %s 0}}", buildTmuxSendCond(p), p.Location.Instance, p.ID)
}

func ternTargetViewerCondition(p Pane) string {
	loc := p.Location
	cond := fmt.Sprintf("#{&&:#{==:#{pane_dead},0},#{==:#{pane_pid},%d}}", p.rootPID)
	if p.rawCmd != "" && tmuxFormatSafeValue(p.rawCmd) {
		cond = fmt.Sprintf("#{&&:%s,#{==:#{pane_current_command},%s}}", cond, p.rawCmd)
	}
	if tmuxFormatSafeValue(p.Tag) {
		cond = fmt.Sprintf("#{&&:%s,#{==:#{@ax_session},%s}}", cond, p.Tag)
	}
	cond = fmt.Sprintf("#{&&:%s,#{==:#{session_id},%s}}", cond, loc.SessionID)
	cond = fmt.Sprintf("#{&&:%s,#{==:#{window_id},%s}}", cond, loc.WindowID)
	return fmt.Sprintf("#{&&:%s,#{==:#{pid}:#{start_time} #{pane_id} #{synchronize-panes},%s %s 0}}", cond, loc.Instance, p.ID)
}

// Use the same @ax_viewer convention as browser terminals, linking only the
// single target window into a private viewer session. When that window closes,
// detach-on-destroy forces the viewer client to exit rather than drifting onto
// another window in the source session.
// All values interpolated into the tmux command language are validated numeric
// IDs or generated hex. Never interpolate names, titles, paths or shell text.
func ternViewerArgs(socket string, p Pane) []string {
	args, _ := tmuxViewerArgs(socket, p, ternViewerCondition(p), ternViewerPrefix)
	return args
}

func tmuxViewerArgs(socket string, p Pane, cond, prefix string) ([]string, string) {
	var nonce [8]byte
	rand.Read(nonce[:])
	viewer := prefix + hex.EncodeToString(nonce[:])
	loc := p.Location
	src := loc.tmuxTarget() + "." + p.ID
	window := viewer + ":" + loc.WindowID
	commands := []string{
		"new-session -d -s " + viewer + " 'exec sleep 60'",
		"set-option -t " + viewer + " @ax_viewer 1",
		"set-option -t " + viewer + " status off",
		"set-option -t " + viewer + " detach-on-destroy on",
		"link-window -k -s " + loc.SessionID + ":" + loc.WindowID + " -t " + viewer + ":^",
		"set-option -t " + viewer + " destroy-unattached on",
		"select-pane -Z -t " + window + "." + p.ID,
		"attach-session -E -f ignore-size -t " + viewer,
	}
	return []string{"-N", "-S", socket, "if-shell", "-F", "-t", src, cond, strings.Join(commands, " ; "), "display-message -p 'AgentSwitch: tmux Location changed; refresh and retry'"}, viewer
}

// Only an attached client in this exact Tern window counts as an existing
// viewer. A title, a cached pane ID, or another window's client is not enough.
func viewerBlock(sock string, p Pane, panes []Pane) (string, error) {
	return viewerBlockWithCond(sock, p, panes, ternViewerCondition(p))
}

func viewerBlockWithCond(sock string, p Pane, panes []Pane, cond string) (string, error) {
	refreshed := false
	return tmuxViewerBlock(sock, p, cond, ternViewerPrefix, func(pid int) (string, error) {
		block := ternViewerBlock(panes, pid)
		if block == "" && !refreshed && currentTern().Active() {
			// Another caller may have created a viewer while we waited for the lock.
			fresh, err := currentTern().Inventory()
			if err != nil {
				return "", err
			}
			panes, refreshed = fresh.Panes, true
			block = ternViewerBlock(panes, pid)
		}
		return block, nil
	})
}

func tmuxViewerBlock(sock string, p Pane, cond, prefix string, lookup func(int) (string, error)) (string, error) {
	rows, err := tmuxStdout("-N", "-S", sock,
		"if-shell", "-F", "-t", p.Location.tmuxTarget()+"."+p.ID, cond,
		"display-message -p 1", "display-message -p 0", ";",
		"list-clients", "-F", "#{pid}:#{start_time}\t#{window_id}\t#{pane_id}\t#{@ax_viewer}\t#{session_name}\t#{client_pid}")
	if err != nil {
		return "", fmt.Errorf("inspect tmux clients: %w", err)
	}
	verified, clients, _ := strings.Cut(string(rows), "\n")
	if verified != "1" {
		return "", errors.New("tmux pane changed, exited, or has synchronized input; refresh and retry")
	}
	for row := range strings.SplitSeq(clients, "\n") {
		f := strings.Split(row, "\t")
		if len(f) != 6 || f[0] != p.Location.Instance || f[1] != p.Location.WindowID || f[3] != "1" || !strings.HasPrefix(f[4], prefix) {
			continue
		}
		pid, err := strconv.Atoi(f[5])
		if err != nil || pid <= 0 {
			continue
		}
		block, err := lookup(pid)
		if err != nil {
			return "", err
		}
		if block == "" {
			continue
		}
		if f[2] != p.ID {
			target := p.Location.tmuxTarget() + "." + p.ID
			out, err := tmuxStdout("-N", "-S", sock, "if-shell", "-F", "-t", target, cond,
				"select-pane -Z -t "+target, "display-message -p changed")
			if err != nil || len(out) != 0 {
				return "", errors.New("tmux pane changed before viewer focus; refresh and retry")
			}
		}
		return block, nil
	}
	return "", nil
}

func ternViewerBlock(panes []Pane, pid int) string {
	for _, block := range panes {
		if block.PID != pid || block.Dead {
			continue
		}
		if owner, raw, ok := unwrapComposite(block.ID); ok && owner == "tern" {
			return raw
		} else if !ok && strings.HasPrefix(block.ID, "tern:") {
			return block.ID // fresh, non-composite Tern inventory
		}
	}
	return ""
}

func (t ternMux) viewTmuxWithCond(socket string, p Pane, panes []Pane, cond string) error {
	if existing, err := viewerBlockWithCond(socket, p, panes, cond); err != nil {
		return err
	} else if existing != "" {
		return t.Focus(existing)
	}
	path, err := exec.LookPath("tmux")
	if err != nil {
		return err
	}
	args, viewer := tmuxViewerArgs(socket, p, cond, ternViewerPrefix)
	cmd := "exec env -u TMUX -u TMUX_PANE -u AX_SESSION_ID " + shell.QuotePosix(path) + " " + quoteShellArgv(args)
	if err := t.Open("", "tmux "+p.Location.DisplayPath(), cmd, "", "", true); err != nil {
		return err
	}
	// Keep tern-viewer.lock until this exact client is visible to the next
	// caller. A different Tern window may already be viewing the same Target.
	return waitForTernViewer(socket, viewer)
}

func waitForTernViewer(socket, viewer string) error {
	return waitForTmuxViewer(socket, viewer, 0)
}

func waitForTmuxViewer(socket, viewer string, expectedPID int) error {
	deadline := time.Now().Add(600 * time.Millisecond)
	for {
		rows, err := tmuxStdout("-N", "-S", socket, "list-clients", "-F", "#{@ax_viewer}\t#{session_name}\t#{client_pid}")
		if err != nil {
			return fmt.Errorf("wait for tmux viewer: %w", err)
		}
		for row := range strings.SplitSeq(string(rows), "\n") {
			flag, rest, _ := strings.Cut(row, "\t")
			session, client, _ := strings.Cut(rest, "\t")
			if flag == "1" && session == viewer && (expectedPID == 0 || client == strconv.Itoa(expectedPID)) {
				return nil
			}
		}
		if time.Now().After(deadline) {
			return errors.New("tmux viewer did not attach; inspect the viewer before retrying")
		}
		time.Sleep(40 * time.Millisecond)
	}
}

type ternViewerClient struct {
	source   string // original tmux session for Rex; legacy Tern viewers link by window
	instance string
	windowID string
	paneID   string
	pid      int
}

var ternViewerClientsFn = queryTernViewerClients

func queryTernViewerClients(sockets []string) map[int]ternViewerClient {
	out := map[int]ternViewerClient{}
	for _, sock := range sockets {
		rows, err := tmuxStdout("-N", "-S", sock, "list-clients", "-F",
			"#{pid}:#{start_time}\t#{window_id}\t#{pane_id}\t#{@ax_viewer}\t#{session_name}\t#{client_pid}")
		if err != nil {
			continue
		}
		for row := range strings.SplitSeq(string(rows), "\n") {
			f := strings.Split(row, "\t")
			if len(f) != 6 || f[3] != "1" {
				continue
			}
			var source string
			if suffix, rex := strings.CutPrefix(f[4], rexViewerPrefix); rex {
				id, _, ok := strings.Cut(suffix, "-")
				source = "$" + id
				if !ok || !isValidTmuxID(source, '$') {
					continue
				}
			} else if !strings.HasPrefix(f[4], ternViewerPrefix) {
				continue
			}
			pid, err := strconv.Atoi(f[5])
			if err != nil || pid <= 0 {
				continue
			}
			out[pid] = ternViewerClient{
				source:   source,
				instance: f[0],
				windowID: f[1],
				paneID:   f[2],
				pid:      pid,
			}
		}
	}
	return out
}

// deduplicateTernTmuxViewers treats Tern tabs and Rex windows containing only
// @ax_viewer tmux clients as viewports rather than separate Locations.
// Their blocks are retained in inv.viewerPanes so viewer reuse still works,
// and an Origin inside a viewer tab resolves through to the authoritative
// tmux Target and pane.
func deduplicateTernTmuxViewers(inv *Inventory) {
	if inv == nil || (inv.memberScopes["tern"] == "" && inv.memberScopes["rex"] == "") || inv.memberScopes["tmux"] == "" {
		return
	}
	sockSeen := map[string]bool{}
	var sockets []string
	for _, rec := range inv.Windows {
		owner, _, wrapped := unwrapCompositeLocation(rec.Location)
		if !wrapped || owner != "tmux" {
			continue
		}
		if sock, ok := inv.TmuxSocket(rec.Location); ok && !sockSeen[sock] {
			sockSeen[sock] = true
			sockets = append(sockets, sock)
		}
	}
	if len(sockets) == 0 {
		return
	}
	clients := ternViewerClientsFn(sockets)
	if len(clients) == 0 {
		return
	}
	tmuxByPane := map[string]Pane{}
	for _, p := range inv.Panes {
		if p.Dead {
			continue
		}
		owner, rawLoc, wrapped := unwrapCompositeLocation(p.Location)
		if !wrapped || owner != "tmux" {
			continue
		}
		_, rawID, _ := unwrapComposite(p.ID)
		paneKey := rawLoc.Instance + "\x00" + rawLoc.WindowID + "\x00" + rawID
		if inv.memberScopes["tern"] != "" {
			tmuxByPane[paneKey] = p
		}
		if inv.memberScopes["rex"] != "" {
			tmuxByPane[paneKey+"\x00"+rawLoc.SessionID] = p
		}
	}

	type tabCounts struct{ total, viewers int }
	counts := map[string]*tabCounts{}
	viewerTargetByPane := map[string]Pane{}
	for _, p := range inv.Panes {
		if p.Dead {
			continue
		}
		owner, _, wrapped := unwrapCompositeLocation(p.Location)
		if !wrapped || (owner != "tern" && owner != "rex") {
			continue
		}
		tabKey := p.Location.Key()
		c := counts[tabKey]
		if c == nil {
			c = &tabCounts{}
			counts[tabKey] = c
		}
		c.total++
		vc, ok := clients[p.PID]
		if !ok || (owner == "rex") != (vc.source != "") || normalizeExecBase(p.Cmd) != "tmux" || p.Agent != "" || p.SessionID != "" {
			continue
		}
		c.viewers++
		paneKey := vc.instance + "\x00" + vc.windowID + "\x00" + vc.paneID
		if vc.source != "" {
			paneKey += "\x00" + vc.source
		}
		if tp, ok := tmuxByPane[paneKey]; ok {
			viewerTargetByPane[p.ID] = tp
		}
	}

	hiddenTabs := map[string]bool{}
	for tabKey, c := range counts {
		if c.total > 0 && c.viewers == c.total {
			hiddenTabs[tabKey] = true
		}
	}
	if tp, ok := viewerTargetByPane[inv.OriginPane]; ok {
		inv.Origin = tp.Location
		inv.OriginPane = tp.ID
	} else if hiddenTabs[inv.Origin.Key()] {
		// A split may have closed between snapshots. Never substitute its sibling.
		inv.Origin, inv.OriginPane = Location{}, ""
	}
	if len(hiddenTabs) == 0 {
		return
	}

	hiddenParents := map[string]bool{}
	for key, rec := range inv.Windows {
		if hiddenTabs[key] {
			hiddenParents[rec.Location.ParentKey()] = true
			delete(inv.Windows, key)
		}
	}
	for parentKey := range hiddenParents {
		hasChild := false
		for _, rec := range inv.Windows {
			if rec.Location.IsTarget() && rec.Location.ParentKey() == parentKey {
				hasChild = true
				break
			}
		}
		if !hasChild {
			delete(inv.Windows, parentKey+"\x00")
		}
	}

	kept := inv.Panes[:0]
	for _, p := range inv.Panes {
		if hiddenTabs[p.Location.Key()] {
			inv.viewerPanes = append(inv.viewerPanes, p)
			continue
		}
		kept = append(kept, p)
	}
	inv.Panes = kept
}
