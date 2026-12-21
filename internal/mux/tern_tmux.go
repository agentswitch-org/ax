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
	"github.com/agentswitch-org/ax/internal/shell"
)

// FocusSession visits a live Session from the interactive picker or attach.
// A tmux switch-client cannot bring a different terminal's client into Tern.
// Share the original PTY through a private single-window linked client instead.
// The agent and its AX identity stay exclusively in the original tmux Target.
func FocusSession(m Multiplexer, inv *Inventory, target string) error {
	owner, raw, wrapped := unwrapComposite(target)
	if !wrapped || owner != "tmux" || DetectedName() != "tern" {
		return m.Focus(target)
	}
	t := currentTern()
	if inv == nil || inv.memberScopes["tern"] != t.scope() || !isValidTmuxID(raw, '%') {
		return errors.New("refresh the Tern and tmux Locations before opening this Session")
	}
	for _, p := range inv.Panes {
		if p.ID != target {
			continue
		}
		sock, ok := inv.TmuxSocket(p.Location)
		if !ok {
			return errors.New("cannot verify the tmux socket for this Target")
		}
		_, loc, _ := unwrapCompositeLocation(p.Location)
		p.Location, p.ID = loc, raw
		if p.Dead || p.CodexOpenElsewhere || p.Shell() || p.rootPID <= 0 || !isValidTmuxInstance(loc.Instance) || !isValidTmuxID(loc.SessionID, '$') || !isValidTmuxID(loc.WindowID, '@') {
			return errors.New("the tmux Session is no longer available")
		}
		return axdir.WithLock(filepath.Join(axdir.State("locations"), "tern-viewer.lock"), func() error {
			return t.viewTmux(sock, p, inv.ternViewerSearchPanes())
		})
	}
	return errors.New("the selected tmux pane is no longer live")
}

// FocusLocation visits a live non-Session Target from the interactive picker.
// When called from inside Tern for a tmux Target, open or reuse a private
// single-window linked viewer tab rather than invoking tmux switch-client.
func FocusLocation(m Multiplexer, inv *Inventory, dst Location) (string, error) {
	owner, rawLoc, wrapped := unwrapCompositeLocation(dst)
	if wrapped && owner == "tmux" && DetectedName() == "tern" {
		return focusTmuxLocationFromTern(inv, dst, rawLoc)
	}
	windows, ok := m.(WindowActions)
	if !ok {
		return "", errors.New("this multiplexer does not support focusing a Target")
	}
	return windows.FocusLocation(dst)
}

// FocusPane visits a live non-agent pane (shell, editor, tool) from the picker.
// When called from inside Tern for a tmux pane, it opens or reuses a private
// single-window linked viewer tab targeting that exact pane with the verified
// target condition instead of invoking tmux switch-client.
func FocusPane(m Multiplexer, inv *Inventory, p Pane) error {
	if p.Dead {
		return errors.New("the selected pane is no longer live")
	}
	owner, rawID, wrapped := unwrapComposite(p.ID)
	if wrapped && owner == "tmux" && DetectedName() == "tern" {
		return focusTmuxPaneFromTern(inv, p, rawID)
	}
	if target := p.Target(); target != "" {
		return m.Focus(target)
	}
	if p.Location.IsTarget() {
		_, err := FocusLocation(m, inv, p.Location)
		return err
	}
	return errors.New("the selected pane has no focusable Target")
}

func focusTmuxPaneFromTern(inv *Inventory, p Pane, rawID string) error {
	t := currentTern()
	if inv == nil || inv.memberScopes["tern"] != t.scope() || !isValidTmuxID(rawID, '%') {
		return errors.New("refresh the Tern and tmux Locations before opening this pane")
	}
	_, rawLoc, wrapped := unwrapCompositeLocation(p.Location)
	if !wrapped || !rawLoc.IsTarget() {
		return errors.New("the tmux Target is no longer available")
	}
	sock, ok := inv.TmuxSocket(p.Location)
	if !ok {
		return errors.New("cannot verify the tmux socket for this Target")
	}
	rawPane := p
	rawPane.Location, rawPane.ID = rawLoc, rawID
	if rawPane.Dead || rawPane.rootPID <= 0 || !isValidTmuxInstance(rawLoc.Instance) || !isValidTmuxID(rawLoc.SessionID, '$') || !isValidTmuxID(rawLoc.WindowID, '@') {
		return errors.New("the tmux pane is no longer available")
	}
	return axdir.WithLock(filepath.Join(axdir.State("locations"), "tern-viewer.lock"), func() error {
		return t.viewTmuxWithCond(sock, rawPane, inv.ternViewerSearchPanes(), ternTargetViewerCondition(rawPane))
	})
}

func focusTmuxLocationFromTern(inv *Inventory, dst, rawLoc Location) (string, error) {
	t := currentTern()
	if inv == nil || inv.memberScopes["tern"] != t.scope() || !rawLoc.IsTarget() {
		return "", errors.New("refresh the Tern and tmux Locations before opening this Target")
	}
	dstKey := dst.Key()
	// Only tmux's active pane carries the window layout. Visiting a Target
	// (rather than a specific Session) must not change the active split.
	var active string
	for _, p := range inv.Panes {
		if !p.Dead && p.Location.Key() == dstKey && p.WindowLayout != "" {
			active = p.ID
			break
		}
	}
	for _, p := range inv.Panes {
		if active != "" && p.ID != active {
			continue
		}
		if p.Dead || p.Location.Key() != dstKey {
			continue
		}
		owner, rawID, wrapped := unwrapComposite(p.ID)
		if !wrapped || owner != "tmux" || !isValidTmuxID(rawID, '%') {
			continue
		}
		sock, ok := inv.TmuxSocket(p.Location)
		if !ok {
			return "", errors.New("cannot verify the tmux socket for this Target")
		}
		rawPane := p
		rawPane.Location, rawPane.ID = rawLoc, rawID
		if rawPane.rootPID <= 0 || !isValidTmuxInstance(rawLoc.Instance) || !isValidTmuxID(rawLoc.SessionID, '$') || !isValidTmuxID(rawLoc.WindowID, '@') {
			return "", errors.New("the tmux Target is no longer available")
		}
		err := axdir.WithLock(filepath.Join(axdir.State("locations"), "tern-viewer.lock"), func() error {
			return t.viewTmuxWithCond(sock, rawPane, inv.ternViewerSearchPanes(), ternTargetViewerCondition(rawPane))
		})
		if err != nil {
			return "", err
		}
		return p.ID, nil
	}
	return "", errors.New("the selected tmux Target is no longer live")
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
	args, _ := ternViewerArgsWithCond(socket, p, ternViewerCondition(p))
	return args
}

func ternViewerArgsWithCond(socket string, p Pane, cond string) ([]string, string) {
	var nonce [8]byte
	rand.Read(nonce[:])
	viewer := ternViewerPrefix + hex.EncodeToString(nonce[:])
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
	return []string{"-N", "-S", socket, "if-shell", "-F", "-t", src, cond, strings.Join(commands, " ; "), "display-message -p 'AX: tmux Target changed; refresh and retry'"}, viewer
}

// Only an attached client in this exact Tern window counts as an existing
// viewer. A title, a cached pane ID, or another window's client is not enough.
func viewerBlock(sock string, p Pane, panes []Pane) (string, error) {
	return viewerBlockWithCond(sock, p, panes, ternViewerCondition(p))
}

func viewerBlockWithCond(sock string, p Pane, panes []Pane, cond string) (string, error) {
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
	refreshed := false
	for row := range strings.SplitSeq(clients, "\n") {
		f := strings.Split(row, "\t")
		if len(f) != 6 || f[0] != p.Location.Instance || f[1] != p.Location.WindowID || f[3] != "1" || !strings.HasPrefix(f[4], ternViewerPrefix) {
			continue
		}
		pid, err := strconv.Atoi(f[5])
		if err != nil || pid <= 0 {
			continue
		}
		block := ternViewerBlock(panes, pid)
		if block == "" && !refreshed && currentTern().Active() {
			// A second caller may have collected its inventory before the
			// first acquired the lock. Refresh only on an unknown client.
			fresh, err := currentTern().Inventory()
			if err != nil {
				return "", err
			}
			panes, refreshed = fresh.Panes, true
			block = ternViewerBlock(panes, pid)
		}
		if block == "" {
			continue
		}
		if f[2] != p.ID {
			if err := runTmux("-N", "-S", sock, "select-pane", "-Z", "-t", f[4]+":"+p.Location.WindowID+"."+p.ID); err != nil {
				return "", err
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

func (t ternMux) viewTmux(socket string, p Pane, panes []Pane) error {
	return t.viewTmuxWithCond(socket, p, panes, ternViewerCondition(p))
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
	args, viewer := ternViewerArgsWithCond(socket, p, cond)
	cmd := "exec env -u TMUX -u TMUX_PANE -u AX_SESSION_ID " + shell.QuotePosix(path) + " " + quoteShellArgv(args)
	if err := t.Open("", "tmux "+p.Location.DisplayPath(), cmd, "", "", true); err != nil {
		return err
	}
	// Keep tern-viewer.lock until this exact client is visible to the next
	// caller. A different Tern window may already be viewing the same Target.
	return waitForTernViewer(socket, viewer)
}

func waitForTernViewer(socket, viewer string) error {
	deadline := time.Now().Add(600 * time.Millisecond)
	for {
		rows, err := tmuxStdout("-N", "-S", socket, "list-clients", "-F", "#{@ax_viewer}\t#{session_name}")
		if err != nil {
			return fmt.Errorf("wait for tmux viewer: %w", err)
		}
		for row := range strings.SplitSeq(string(rows), "\n") {
			if row == "1\t"+viewer {
				return nil
			}
		}
		if time.Now().After(deadline) {
			return errors.New("tmux viewer did not attach; inspect the Tern tab before retrying")
		}
		time.Sleep(40 * time.Millisecond)
	}
}

type ternViewerClient struct {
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
			if len(f) != 6 || f[3] != "1" || !strings.HasPrefix(f[4], ternViewerPrefix) {
				continue
			}
			pid, err := strconv.Atoi(f[5])
			if err != nil || pid <= 0 {
				continue
			}
			out[pid] = ternViewerClient{
				instance: f[0],
				windowID: f[1],
				paneID:   f[2],
				pid:      pid,
			}
		}
	}
	return out
}

// deduplicateTernTmuxViewers treats Tern tabs that contain only AX-managed
// @ax_viewer tmux clients as viewports rather than separate Locations.
// Their blocks are retained in inv.viewerPanes so viewer reuse still works,
// and an Origin inside a viewer tab resolves through to the authoritative
// tmux Target and pane.
func deduplicateTernTmuxViewers(inv *Inventory) {
	if inv == nil || inv.memberScopes["tern"] == "" || inv.memberScopes["tmux"] == "" {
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
		tmuxByPane[paneKey] = p
	}

	type tabCounts struct{ total, viewers int }
	counts := map[string]*tabCounts{}
	viewerTargetByPane := map[string]Pane{}
	for _, p := range inv.Panes {
		if p.Dead {
			continue
		}
		owner, _, wrapped := unwrapCompositeLocation(p.Location)
		if !wrapped || owner != "tern" {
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
		if !ok || normalizeExecBase(p.Cmd) != "tmux" || p.Agent != "" || p.SessionID != "" {
			continue
		}
		c.viewers++
		paneKey := vc.instance + "\x00" + vc.windowID + "\x00" + vc.paneID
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
