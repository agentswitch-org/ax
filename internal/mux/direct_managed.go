package mux

import (
	"cmp"
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"

	"github.com/agentswitch-org/ax/internal/broker"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/shell"
)

// IsVerifiedSplit reports whether the current picker process is running
// directly inside a verified tiled split or as a native popup (tmux, Tern, or
// Rex) whose verified origin is a tiled split (>= 2 live tiled panes/blocks).
func IsVerifiedSplit(m Multiplexer) bool {
	if IsDirectSplit(m) {
		return true
	}
	if TmuxPicker() {
		member, _ := unwrapCompositeMember(m, "tmux")
		switch member.(type) {
		case tmux, *probedTmux:
		default:
			return false
		}
		s, err := tmuxPickerSource()
		if err != nil {
			return false
		}
		panes, err := s.windowPanes()
		return err == nil && len(panes) >= 2
	}
	if TernPicker() {
		member, _ := unwrapCompositeMember(m, "tern")
		t, ok := member.(ternMux)
		if !ok || !ternCaller() || t != currentTern() || os.Getenv("TERN_PANE") == os.Getenv("AX_ORIGIN_TERN_PANE") {
			return false
		}
		before, src, err := t.pickerSnapshot()
		if err != nil {
			return false
		}
		_, picker := before.shownBlock()
		if picker.PIP == nil {
			return false
		}
		tiled := before.tiledBlocks(src)
		return len(tiled) >= 2 && slices.Contains(tiled, picker.PIP.Owner)
	}
	if RexPicker() {
		r, args, handled, err := rexPopupArgs(m)
		if !handled || err != nil || args["origin"] == "" {
			return false
		}
		var snap struct {
			Revision uint64
			Tiled    int
			Origin   *rexManagedTarget
		}
		if err := r.request(context.Background(), args, &snap, "do", "-s", r.caller, "-b", r.caller, "-e", rexManagedSplitOrigin, "--args", "-"); err != nil {
			return false
		}
		return snap.Revision != 0 && snap.Tiled >= 2 && snap.Origin != nil &&
			snap.Origin.Window == args["window"] && snap.Origin.Block == args["origin"]
	}
	return false
}

// IsDirectSplit reports whether the current process is running directly inline
// (not inside a popup) in a verified native split (>= 2 live tiled panes or
// blocks in the calling window/tab) of the calling multiplexer.
func IsDirectSplit(m Multiplexer) bool {
	switch DetectedName() {
	case "tmux":
		if TmuxPicker() {
			return false
		}
		member, _ := unwrapCompositeMember(m, "tmux")
		switch member.(type) {
		case tmux, *probedTmux:
		default:
			return false
		}
		s, err := readTmuxDirect()
		if err != nil {
			return false
		}
		panes, err := s.windowPanes()
		return err == nil && len(panes) >= 2
	case "tern":
		if TernPicker() {
			return false
		}
		member, _ := unwrapCompositeMember(m, "tern")
		t, ok := member.(ternMux)
		if !ok || !ternCaller() || t != currentTern() {
			return false
		}
		s, src, err := t.directSnapshot()
		return err == nil && len(s.tiledBlocks(src)) >= 2
	case "rex":
		if RexPicker() {
			return false
		}
		r, args, ok := rexDirectArgs(m)
		if !ok {
			return false
		}
		tiled, err := r.directSplitCount(args)
		return err == nil && tiled >= 2
	case "zellij":
		member, _ := unwrapCompositeMember(m, "zellij")
		switch member.(type) {
		case zellij, *probedZellij:
		default:
			return false
		}
		tiled, floating, ok := zellijCallerState()
		return ok && !floating && tiled >= 2
	case "herdr":
		member, _ := unwrapCompositeMember(m, "herdr")
		h, ok := unwrapHerdr(member)
		if !ok {
			return false
		}
		tiled, ok := h.directTiledCount()
		return ok && tiled >= 2
	case "herdr-app":
		if os.Getenv("AX_DESKTOP_ORIGIN") != "" {
			return false
		}
		member, _ := unwrapCompositeMember(m, "herdr-app")
		d, ok := unwrapDesktop(member)
		if !ok {
			return false
		}
		tiled, ok := d.directTiledCount()
		return ok && tiled >= 2
	}
	if ext := findDirectExternalMux(m); ext != nil {
		tiled, ok := externalDirectTiledCount(ext)
		return ok && tiled >= 2
	}
	return false
}

// VisitManagedDirect routes a direct inline shell picker (`ax` / `ax pick`)
// and generic launcher popups (Herdr TUI, Herdr Desktop, Zellij floating) for
// a live managed Session:
//   - ALWAYS reuse and focus an already-open verified viewer across reachable
//     same-client native parents first, even when invoked from a fresh split.
//   - Only if unopened here: a verified tiled direct split stays inline
//     (handled=false), while an unsplit tiled shell or floating/disposable
//     launcher opens a new tab/window in the calling native parent.
func VisitManagedDirect(m Multiplexer, id, run, title string, host config.Host, verifyPeer PopupPeer) (bool, error) {
	switch DetectedName() {
	case "tmux":
		if TmuxPicker() {
			return false, nil
		}
		member, _ := unwrapCompositeMember(m, "tmux")
		switch member.(type) {
		case tmux, *probedTmux:
		default:
			return false, nil
		}
		s, err := readTmuxDirect()
		if err != nil {
			return false, nil
		}
		visit, err := managedPopupCommand(id, run, host, verifyPeer)
		if err != nil {
			return true, err
		}
		if reused, err := s.reuseManaged(visit); reused || err != nil {
			return true, err
		}
		panes, err := s.windowPanes()
		if err != nil {
			return true, err
		}
		if len(panes) >= 2 {
			if err := visit.checkCreation(); err != nil {
				return true, err
			}
			return false, nil
		}
		return true, s.createManagedWindow(visit)
	case "tern":
		if TernPicker() {
			return false, nil
		}
		member, _ := unwrapCompositeMember(m, "tern")
		t, ok := member.(ternMux)
		if !ok || !ternCaller() || t != currentTern() {
			return false, nil
		}
		before, src, err := t.directSnapshot()
		if err != nil {
			return false, nil
		}
		visit, err := managedPopupCommand(id, run, host, verifyPeer)
		if err != nil {
			return true, err
		}
		if host.Name != "" || len(visit.owner.Clients) > 0 {
			if reused, err := t.reuseManaged(before, src, src.Block, visit, true); reused || err != nil {
				return true, err
			}
		}
		if len(before.tiledBlocks(src)) >= 2 {
			if err := visit.checkCreation(); err != nil {
				return true, err
			}
			return false, nil
		}
		return true, t.createManagedTab(before, src, visit, true)
	case "rex":
		if RexPicker() {
			return false, nil
		}
		r, args, ok := rexDirectArgs(m)
		if !ok {
			return false, nil
		}
		visit, err := managedPopupCommand(id, run, host, verifyPeer)
		if err != nil {
			return true, err
		}
		if reused, err := r.reuseManaged(args, visit); reused || err != nil {
			return true, err
		}
		tiled, err := r.directSplitCount(args)
		if err != nil {
			return true, err
		}
		if tiled >= 2 {
			if err := visit.checkCreation(); err != nil {
				return true, err
			}
			return false, nil
		}
		return true, r.createManagedTab(args, visit)
	case "zellij":
		member, _ := unwrapCompositeMember(m, "zellij")
		switch member.(type) {
		case zellij, *probedZellij:
		default:
			return false, nil
		}
		tiled, floating, ok := zellijCallerState()
		if !ok {
			return false, nil
		}
		return visitGenericDirectManaged(member, id, run, title, host, verifyPeer, genericDirectOpts{
			excludeOriginPane:    true,
			stayInlineIfUnopened: !floating && tiled >= 2,
			parentReachable:      zellijOtherSessionUnattached,
		})
	case "herdr":
		member, _ := unwrapCompositeMember(m, "herdr")
		h, ok := unwrapHerdr(member)
		if !ok {
			return false, nil
		}
		tiled, isDirect := h.directTiledCount()
		excludeOrigin := true
		stayInline := false
		if isDirect {
			stayInline = tiled >= 2
		} else if h.isPopupCaller() {
			excludeOrigin = false
		} else {
			return false, nil
		}
		return visitGenericDirectManaged(h, id, run, title, host, verifyPeer, genericDirectOpts{
			supportsPeerPIDReuse: true,
			excludeOriginPane:    excludeOrigin,
			stayInlineIfUnopened: stayInline,
		})
	case "herdr-app":
		member, _ := unwrapCompositeMember(m, "herdr-app")
		d, ok := unwrapDesktop(member)
		if !ok {
			return false, nil
		}
		if os.Getenv("AX_DESKTOP_ORIGIN") != "" {
			return visitGenericDirectManaged(d, id, run, title, host, verifyPeer, genericDirectOpts{
				supportsPeerPIDReuse: true,
				excludeOriginPane:    false,
				stayInlineIfUnopened: false,
			})
		}
		tiled, ok := d.directTiledCount()
		if !ok {
			return false, nil
		}
		return visitGenericDirectManaged(d, id, run, title, host, verifyPeer, genericDirectOpts{
			supportsPeerPIDReuse: true,
			excludeOriginPane:    true,
			stayInlineIfUnopened: tiled >= 2,
		})
	}
	if ext := findDirectExternalMux(m); ext != nil {
		if tiled, ok := externalDirectTiledCount(ext); ok {
			return visitGenericDirectManaged(ext, id, run, title, host, verifyPeer, genericDirectOpts{
				excludeOriginPane:    true,
				stayInlineIfUnopened: tiled >= 2,
			})
		}
	}
	return false, nil
}

// ReuseSSHViewer checks whether an unmanaged/stopped peer SSH Session already
// has a verified viewer open in a reachable same-client parent of the invoking
// multiplexer, and focuses it without launching a duplicate SSH process.
func ReuseSSHViewer(m Multiplexer, key, dir, command, endpoint string) (bool, error) {
	switch DetectedName() {
	case "tern":
		return reuseTernDirectSSH(m, key, dir, command, endpoint)
	case "rex":
		return reuseRexDirectSSH(m, key, dir, command, endpoint)
	case "tmux":
		return reuseTmuxDirectSSH(m, key, dir, command, endpoint)
	}
	return false, nil
}

// RecordDirectSSHViewer records the invoking direct tiled split as the active
// SSH viewer right before inline syscall.Exec so subsequent visits from any
// reachable tab, split, or popup reuse and focus this exact split.
func RecordDirectSSHViewer(m Multiplexer, key, dir, command, endpoint string) {
	switch DetectedName() {
	case "tern":
		recordTernDirectSSH(m, key, dir, command, endpoint)
	case "rex":
		recordRexDirectSSH(m, key, dir, command, endpoint)
	case "tmux":
		recordTmuxDirectSSH(m, key, dir, command, endpoint)
	}
}

func unwrapHerdr(m Multiplexer) (herdr, bool) {
	switch h := m.(type) {
	case herdr:
		return h, h.Active()
	case *probedHerdr:
		resolved := h.resolve()
		return resolved, resolved.Active()
	}
	return herdr{}, false
}

func unwrapDesktop(m Multiplexer) (desktop, bool) {
	switch m.(type) {
	case desktop, *probedDesktop:
		return desktop{}, desktopCaller()
	}
	return desktop{}, false
}

func zellijCallerState() (tiled int, floating, ok bool) {
	session := os.Getenv("ZELLIJ_SESSION_NAME")
	rawPane := strings.TrimPrefix(os.Getenv("ZELLIJ_PANE_ID"), "terminal_")
	if session == "" || !isDigits(rawPane) {
		return 0, false, false
	}
	paneID, err := strconv.Atoi(rawPane)
	if err != nil {
		return 0, false, false
	}
	panes, err := zellijPanes(session)
	if err != nil {
		return 0, false, false
	}
	var caller *zellijPane
	for i := range panes {
		p := &panes[i]
		if !p.Plugin && p.ID == paneID && !p.Exited && !p.Held && !p.Suppressed {
			caller = p
			break
		}
	}
	if caller == nil {
		return 0, false, false
	}
	if caller.Floating {
		return 0, true, true
	}
	count := 0
	for _, p := range panes {
		if !p.Plugin && !p.Floating && !p.Exited && !p.Held && !p.Suppressed && p.TabID == caller.TabID {
			count++
		}
	}
	return count, false, count >= 1
}

// zellijOtherSessionUnattached reports whether another Zellij session has zero
// attached clients so switching our client there will not disturb another client.
func zellijOtherSessionUnattached(session string) bool {
	if session == "" {
		return false
	}
	out, err := zellijOutput(session, "action", "list-clients")
	if err != nil || out == "" {
		return false
	}
	lines := strings.Split(out, "\n")
	return len(lines) == 1 && strings.HasPrefix(lines[0], "CLIENT_ID")
}

func (h herdr) isPopupCaller() bool {
	snap, err := h.snapshot()
	if err != nil {
		return false
	}
	caller := h.caller(snap)
	return caller.ID != "" && caller.Workspace != "" && caller.Tab != ""
}

func (h herdr) directTiledCount() (int, bool) {
	snap, err := h.snapshot()
	if err != nil {
		return 0, false
	}
	caller := h.caller(snap)
	if caller.ID == "" || caller.Workspace == "" || caller.Tab == "" {
		return 0, false
	}
	// Distinguish a direct tiled shell from Herdr's `type = "popup"` overlay,
	// which runs on its own PTY while inheriting HERDR_PANE_ID / HERDR_ACTIVE_PANE_ID.
	info, err := h.processInfo(caller.ID)
	if err != nil {
		return 0, false
	}
	if info.Shell > 1 {
		if !verifySelfInRootProcess(info.Shell) {
			return 0, false
		}
	} else if info.TTY != "" {
		ttyInfo, err := os.Stat(info.TTY)
		if err != nil {
			return 0, false
		}
		stdinInfo, err := os.Stdin.Stat()
		if err != nil || !os.SameFile(ttyInfo, stdinInfo) {
			return 0, false
		}
	} else {
		return 0, false
	}
	count := 0
	for _, p := range snap.Panes {
		if p.Workspace == caller.Workspace && p.Tab == caller.Tab {
			count++
		}
	}
	return count, count >= 1
}

func (d desktop) directTiledCount() (int, bool) {
	id := os.Getenv("HC_TERMINAL_ID")
	if !desktopAddress(id) {
		return 0, false
	}
	s, err := d.snapshot()
	if err != nil {
		return 0, false
	}
	loc, ok := s.shown[id]
	if !ok || !loc.IsTarget() {
		return 0, false
	}
	t, ok := s.terminals[id]
	if !ok || t.Foreground == nil || t.Foreground.PID <= 1 ||
		(t.Foreground.PID != os.Getpid() && !verifySelfInRootProcess(t.Foreground.PID)) {
		return 0, false
	}
	count := 0
	for _, other := range s.shown {
		if other.Key() == loc.Key() {
			count++
		}
	}
	return count, count >= 1
}

func findDirectExternalMux(m Multiplexer) *externalMux {
	switch cur := m.(type) {
	case *externalMux:
		return cur
	case *compositeMux:
		for _, member := range cur.members {
			if ext, ok := member.backend.(*externalMux); ok && ext.Active() {
				return ext
			}
		}
	}
	return nil
}

func externalDirectTiledCount(e *externalMux) (int, bool) {
	if e == nil || !e.Active() {
		return 0, false
	}
	inv, err := e.Inventory()
	if err != nil || !inv.Origin.IsTarget() || inv.OriginPane == "" {
		return 0, false
	}
	count := 0
	for _, p := range inv.Panes {
		if !p.Dead && p.Location.Key() == inv.Origin.Key() {
			count++
		}
	}
	return count, count >= 1
}

type genericDirectOpts struct {
	supportsPeerPIDReuse bool
	excludeOriginPane    bool
	stayInlineIfUnopened bool
	parentReachable      func(sessionID string) bool
}

func visitGenericDirectManaged(member Multiplexer, id, run, title string, host config.Host, verifyPeer PopupPeer, opts genericDirectOpts) (bool, error) {
	visit, err := managedPopupCommand(id, run, host, verifyPeer)
	if err != nil {
		return true, err
	}
	insp, ok := member.(Inspector)
	if !ok {
		return false, nil
	}
	inv, err := insp.Inventory()
	if err != nil || !inv.Origin.IsTarget() {
		return true, cmp.Or(err, errViewerChanged)
	}
	reachableCache := map[string]bool{}
	parentOK := func(loc Location) bool {
		if loc.Instance != inv.Origin.Instance {
			return false
		}
		if loc.ParentKey() == inv.Origin.ParentKey() || opts.parentReachable == nil {
			return true
		}
		if ok, seen := reachableCache[loc.SessionID]; seen {
			return ok
		}
		ok := opts.parentReachable(loc.SessionID)
		reachableCache[loc.SessionID] = ok
		return ok
	}
	paneRank := func(p Pane) int {
		switch {
		case !opts.excludeOriginPane && p.ID == inv.OriginPane && p.Location.Key() == inv.Origin.Key():
			return 4
		case p.Location.Key() == inv.Origin.Key():
			return 3
		case p.Location.ParentKey() == inv.Origin.ParentKey():
			return 2
		default:
			return 1
		}
	}
	if host.Name == "" {
		var best Pane
		bestRank := 0
		for _, p := range inv.Panes {
			if p.Dead || !p.Location.IsTarget() || (opts.excludeOriginPane && p.ID == inv.OriginPane) {
				continue
			}
			if !p.Managed || !p.SessionVerified || p.SessionID != id || p.PID <= 1 {
				continue
			}
			if !parentOK(p.Location) {
				continue
			}
			now, ok := broker.Lookup(id)
			if !ok || !sameViewerRun(visit.owner, now) || !slices.Contains(now.Clients, p.PID) {
				return true, errViewerChanged
			}
			if rank := paneRank(p); rank > bestRank {
				best, bestRank = p, rank
				if rank == 4 {
					break
				}
			}
		}
		if bestRank > 0 {
			if err := member.Focus(best.Target()); err != nil {
				return true, err
			}
			now, ok := broker.Lookup(id)
			if !ok || !sameViewerRun(visit.owner, now) || !slices.Contains(now.Clients, best.PID) {
				return true, errViewerChanged
			}
			return true, nil
		}
	} else if opts.supportsPeerPIDReuse {
		var best Pane
		bestPID, bestRank := 0, 0
		for _, p := range inv.Panes {
			if p.Dead || !p.Location.IsTarget() || (opts.excludeOriginPane && p.ID == inv.OriginPane) || p.PID <= 1 {
				continue
			}
			if !parentOK(p.Location) {
				continue
			}
			pid := visit.match(p.PID)
			if pid == 0 {
				continue
			}
			if pid < 0 {
				return true, errViewerChanged
			}
			if rank := paneRank(p); rank > bestRank {
				best, bestPID, bestRank = p, pid, rank
				if rank == 4 {
					break
				}
			}
		}
		if bestRank > 0 {
			if err := visit.confirm(best.PID, bestPID); err != nil {
				return true, err
			}
			if err := member.Focus(best.Target()); err != nil {
				return true, err
			}
			return true, visit.confirm(best.PID, bestPID)
		}
	}
	if err := visit.checkCreation(); err != nil {
		return true, err
	}
	if opts.stayInlineIfUnopened {
		return false, nil
	}
	dir, err := os.Getwd()
	if err != nil {
		return true, err
	}
	cmd, err := directManagedWindowCommand(visit.argv, host.Name == "", run)
	if err != nil {
		return true, err
	}
	tabTitle := cmp.Or(title, id)
	return true, member.Open(dir, tabTitle, cmd, "", "", true)
}

func directManagedWindowCommand(argv []string, local bool, run string) (string, error) {
	if len(argv) == 0 {
		return "", errors.New("missing viewer command")
	}
	cfgPath, err := filepath.Abs(config.Path())
	if err != nil {
		return "", err
	}
	ops := []shell.Op{
		shell.SetLiteral("AX_CONFIG", cfgPath),
		shell.Unset("AX_SESSION_ID"),
		shell.Unset("AX_MANAGED_RUN_ID"),
		shell.Unset("AX_DESKTOP_ORIGIN"),
		shell.Unset("AX_ORIGIN_TMUX_PANE"),
		shell.Unset("AX_ORIGIN_TERN_PANE"),
		shell.Unset("AX_REX_ORIGIN"),
		shell.Unset("AX_REX_ORIGIN_SESSION"),
		shell.Unset("AX_REX_ORIGIN_WINDOW"),
		shell.Unset("AX_REX_CLIENT"),
	}
	for _, key := range []string{"HOME", "XDG_CONFIG_HOME", "XDG_STATE_HOME", "XDG_RUNTIME_DIR"} {
		if val, ok := os.LookupEnv(key); ok {
			ops = append(ops, shell.SetLiteral(key, val))
		} else {
			ops = append(ops, shell.Unset(key))
		}
	}
	for _, key := range []string{"AX_TERN_NATIVE_CHAT", "TERN_TSP"} {
		if val, ok := os.LookupEnv(key); ok {
			ops = append(ops, shell.SetLiteral(key, val))
		}
	}
	if local {
		ops = append(ops, shell.SetLiteral("AX_PENDING_VISIT", run))
	}
	words := []string{shell.Invoke(argv[0])}
	for _, arg := range argv[1:] {
		words = append(words, shell.Quote(arg))
	}
	execCmd := strings.Join(words, " ")
	if runtime.GOOS != "windows" {
		execCmd = "exec " + execCmd
	}
	return shell.InheritEnv(ops, execCmd), nil
}
