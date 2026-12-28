package mux

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"

	"github.com/agentswitch-org/ax/internal/broker"
	"github.com/agentswitch-org/ax/internal/config"
)

var errTernPicker = errors.New("cannot verify Tern picker source; reopen AgentSwitch in the source tab")

// TernPicker recognizes launcher intent, not authority. Missing or malformed
// pane metadata must fail the visit rather than silently attaching inline.
func TernPicker() bool {
	if os.Getenv("TERM_PROGRAM") != "tern" || os.Getenv("AX_ORIGIN_TERN_PANE") == "" {
		return false
	}
	name := DetectedName()
	return name == "tern" || name == ""
}

// VisitTernManaged joins only from the native floating launcher, never
// through a probed daemon or a different Tern window.
func VisitTernManaged(m Multiplexer, id, run string, host config.Host, verifyPeer PopupPeer) (bool, error) {
	if !TernPicker() {
		return false, nil
	}
	m, _ = unwrapCompositeMember(m, "tern")
	t, ok := m.(ternMux)
	if !ok || !ternCaller() || t != currentTern() || os.Getenv("TERN_PANE") == os.Getenv("AX_ORIGIN_TERN_PANE") {
		return true, errTernPicker
	}
	return true, t.openManagedTab(id, run, host, verifyPeer)
}

func visitTernManagedResume(m Multiplexer, start func() (broker.Info, error)) (bool, broker.Info, error) {
	if !TernPicker() {
		return false, broker.Info{}, nil
	}
	m, _ = unwrapCompositeMember(m, "tern")
	t, ok := m.(ternMux)
	if !ok || !ternCaller() || t != currentTern() || os.Getenv("TERN_PANE") == os.Getenv("AX_ORIGIN_TERN_PANE") {
		return true, broker.Info{}, errTernPicker
	}
	before, src, err := t.pickerSnapshot()
	if err != nil {
		return true, broker.Info{}, err
	}
	info, err := start()
	if errors.Is(err, ErrResumeNotManaged) {
		return false, broker.Info{}, nil
	}
	if err != nil {
		return true, broker.Info{}, err
	}
	visit, err := managedPopupCommand(info.ID, info.RunID, config.Host{}, nil)
	if err != nil {
		return true, info, fmt.Errorf("Session %s resumed but viewer was not confirmed; inspect before retrying: %w", info.ID, err)
	}
	_, picker := before.shownBlock()
	return true, info, t.openManagedWithSnapshot(before, src, picker.PIP.Owner, visit, false)
}

// Tern retains a focused block in every tab, including hidden ones.
func (s *ternSnapshot) shownBlock() (ternResult, ternBlock) {
	var shown ternResult
	var focused ternBlock
	for _, parent := range s.Sessions {
		if !parent.Shown {
			continue
		}
		if shown.Session != 0 {
			return ternResult{}, ternBlock{}
		}
		shown.Session = parent.ID
		for _, tab := range parent.Tabs {
			if !tab.Shown {
				continue
			}
			if shown.Tab != 0 {
				return ternResult{}, ternBlock{}
			}
			shown.Tab = tab.ID
			for _, b := range tab.Blocks {
				if b.Focused {
					if shown.Block != 0 {
						return ternResult{}, ternBlock{}
					}
					shown.Block, focused = b.ID, b
				}
			}
		}
	}
	return shown, focused
}

func (s *ternSnapshot) pickerSource(caller, origin string) (ternResult, error) {
	src, b := s.shownBlock()
	if !b.running() || ternID(b.ID) != caller || b.PIP == nil || b.PIP.Stashed != nil || ternID(b.PIP.Owner) != origin || caller == origin {
		return ternResult{}, errTernPicker
	}
	loc, _, err := s.find(s.paneID(b.PIP.Owner))
	if err != nil || loc.SessionID != ternID(src.Session) || loc.WindowID != ternID(src.Tab) {
		return ternResult{}, errTernPicker
	}
	return src, nil
}

type ternManagedProcess struct {
	Pane              uint64
	Group             int
	Child, Foreground struct{ PID int }
}

func (t ternMux) managedProcess(block uint64) ternManagedProcess {
	raw, err := t.output(context.Background(), "process", ternID(block))
	var p ternManagedProcess
	if err != nil || json.Unmarshal(raw, &p) != nil || p.Pane != block || p.Child.PID <= 1 {
		return ternManagedProcess{}
	}
	return p
}

// The shortcut and newly launched viewers must be direct foreground children.
// Only an existing connection can be reached through a shell wrapper.
func (t ternMux) managedPID(block uint64) int {
	p := t.managedProcess(block)
	if p.Group <= 1 || p.Child.PID != p.Group || p.Foreground.PID != p.Group {
		return 0
	}
	return p.Group
}

func (t ternMux) pickerSnapshot() (*ternSnapshot, ternResult, error) {
	s, err := t.snapshot()
	if err != nil {
		return nil, ternResult{}, fmt.Errorf("%w: %w", errTernPicker, err)
	}
	src, err := s.pickerSource(os.Getenv("TERN_PANE"), s.origin)
	if err != nil || t.managedPID(src.Block) != os.Getpid() {
		return nil, ternResult{}, errTernPicker
	}
	return s, src, nil
}

func (t ternMux) verifyDirectProcess(block uint64) bool {
	p := t.managedProcess(block)
	return p.Child.PID > 1 && p.Foreground.PID > 1 && p.Group > 1 &&
		verifySelfInRootProcess(p.Child.PID) && verifySelfInRootProcess(p.Foreground.PID)
}

func (t ternMux) directSnapshot() (*ternSnapshot, ternResult, error) {
	s, err := t.snapshot()
	if err != nil {
		return nil, ternResult{}, err
	}
	caller := os.Getenv("TERN_PANE")
	src, b := s.shownBlock()
	if !b.running() || b.PIP != nil || ternID(b.ID) != caller {
		return nil, ternResult{}, errTernPicker
	}
	if !t.verifyDirectProcess(src.Block) {
		return nil, ternResult{}, errTernPicker
	}
	return s, src, nil
}

func (s *ternSnapshot) managedTab(dst ternResult) bool {
	_, tab, err := s.lookup(Location{Instance: s.instance, SessionID: ternID(dst.Session), WindowID: ternID(dst.Tab)})
	if err != nil || len(tab.Blocks) != 1 {
		return false
	}
	b := tab.Blocks[0]
	return b.ID == dst.Block && b.PIP == nil && b.running() && b.Focused
}

// Return live tiled block IDs in the calling tab, excluding floating popups
// and PIP overlays.
func (s *ternSnapshot) tiledBlocks(src ternResult) []uint64 {
	_, current, err := s.lookup(Location{Instance: s.instance, SessionID: ternID(src.Session), WindowID: ternID(src.Tab)})
	if err != nil {
		return nil
	}
	var blocks []uint64
	for _, b := range current.Blocks {
		if b.running() && b.PIP == nil {
			blocks = append(blocks, b.ID)
		}
	}
	return blocks
}

// Order all live tiled terminals in this Tern window (same invoking client):
// current origin block, sibling splits in the current tab, other tabs in the
// calling project/session, then other projects/sessions in this window (shown
// tab and focused block first). Never include floating PIP blocks.
func (s *ternSnapshot) managedTargets(src ternResult, origin uint64, excludeOrigin bool) []ternResult {
	var targets []ternResult
	addTab := func(sid uint64, tab ternTab, originOnly, skipOrigin, focusedFirst bool) {
		addBlock := func(b ternBlock) {
			if !b.running() || b.PIP != nil {
				return
			}
			if originOnly && b.ID != origin {
				return
			}
			if skipOrigin && b.ID == origin {
				return
			}
			targets = append(targets, ternResult{Session: sid, Tab: tab.ID, Block: b.ID})
		}
		if focusedFirst {
			for _, b := range tab.Blocks {
				if b.Focused {
					addBlock(b)
				}
			}
			for _, b := range tab.Blocks {
				if !b.Focused {
					addBlock(b)
				}
			}
			return
		}
		for _, b := range tab.Blocks {
			addBlock(b)
		}
	}
	parent, current, _ := s.lookup(Location{Instance: s.instance, SessionID: ternID(src.Session), WindowID: ternID(src.Tab)})
	if !excludeOrigin {
		addTab(src.Session, current, true, false, false)
	}
	addTab(src.Session, current, false, true, false)
	for _, tab := range parent.Tabs {
		if tab.ID != src.Tab {
			addTab(src.Session, tab, false, false, false)
		}
	}
	for _, other := range s.Sessions {
		if other.ID == src.Session {
			continue
		}
		for _, tab := range other.Tabs {
			if tab.Shown {
				addTab(other.ID, tab, false, false, true)
			}
		}
		for _, tab := range other.Tabs {
			if !tab.Shown {
				addTab(other.ID, tab, false, false, true)
			}
		}
	}
	return targets
}

func (t ternMux) reuseManaged(before *ternSnapshot, src ternResult, origin uint64, visit *popupVisit, direct bool) (bool, error) {
	targets := before.managedTargets(src, origin, direct)
	checkSnap := t.pickerSnapshot
	if direct {
		checkSnap = t.directSnapshot
	}
	unchanged := func() bool {
		s, current, err := checkSnap()
		if err != nil || current != src || s.instance != before.instance {
			return false
		}
		if !direct {
			_, b := s.shownBlock()
			if b.PIP == nil || b.PIP.Owner != origin {
				return false
			}
		}
		return slices.Equal(targets, s.managedTargets(src, origin, direct))
	}
	for _, dst := range targets {
		root := t.managedProcess(dst.Block).Child.PID
		if root <= 1 {
			return false, errViewerChanged
		}
		pid := visit.match(root)
		if pid == 0 {
			continue
		}
		if pid < 0 {
			return false, errViewerChanged
		}
		if err := visit.confirm(root, pid); err != nil {
			return false, err
		}
		if !unchanged() || t.managedProcess(dst.Block).Child.PID != root {
			return false, errViewerChanged
		}
		// Closing the popup already returns to its owner.
		if dst.Block != origin {
			if err := t.blockAction("focus", ternID(dst.Block)); err != nil {
				return false, fmt.Errorf("Tern focus not confirmed; inspect tab %d before retrying: %w", dst.Tab, err)
			}
			after, err := t.snapshot()
			if err != nil || after.instance != before.instance {
				return false, errViewerChanged
			}
			loc, callerBlock, err := after.find(after.paneID(src.Block))
			if err != nil || loc.SessionID != ternID(src.Session) || loc.WindowID != ternID(src.Tab) {
				return false, errTernPicker
			}
			if !direct {
				if callerBlock.PIP == nil || callerBlock.PIP.Owner != origin || t.managedPID(src.Block) != os.Getpid() {
					return false, errTernPicker
				}
			} else {
				if callerBlock.PIP != nil || !t.verifyDirectProcess(src.Block) {
					return false, errTernPicker
				}
			}
			shown, b := after.shownBlock()
			if shown != dst || !b.running() || b.PIP != nil || t.managedProcess(dst.Block).Child.PID != root {
				return false, errViewerChanged
			}
		}
		return true, visit.confirm(root, pid)
	}
	if !unchanged() {
		return false, errViewerChanged
	}
	return false, nil
}

func (t ternMux) openManagedTab(id, run string, host config.Host, verifyPeer PopupPeer) error {
	before, src, err := t.pickerSnapshot()
	if err != nil {
		return err
	}
	visit, err := managedPopupCommand(id, run, host, verifyPeer)
	if err != nil {
		return err
	}
	_, picker := before.shownBlock()
	return t.openManagedWithSnapshot(before, src, picker.PIP.Owner, visit, false)
}

func (t ternMux) openManagedWithSnapshot(before *ternSnapshot, src ternResult, origin uint64, visit *popupVisit, direct bool) error {
	if visit.host.Name != "" || len(visit.owner.Clients) > 0 {
		if reused, err := t.reuseManaged(before, src, origin, visit, direct); reused || err != nil {
			return err
		}
	}
	if !direct {
		tiled := before.tiledBlocks(src)
		if len(tiled) >= 2 && slices.Contains(tiled, origin) {
			p := t.managedProcess(origin)
			if p.Child.PID > 1 && p.Foreground.PID > 1 && p.Group == p.Foreground.PID {
				handled, err := trySplitHandoff(splitOrigin{
					Mux:     "tern",
					Server:  t.socket,
					Window:  t.window,
					Origin:  ternID(origin),
					RootPID: p.Child.PID,
					FgPID:   p.Foreground.PID,
				}, visit, splitHandoffHooks{
					Revalidate: func() error {
						s, current, err := t.pickerSnapshot()
						if err != nil || current != src || s.instance != before.instance {
							return errViewerChanged
						}
						_, b := s.shownBlock()
						if b.PIP.Owner != origin || !slices.Equal(tiled, s.tiledBlocks(src)) {
							return errViewerChanged
						}
						now := t.managedProcess(origin)
						if now.Child.PID != p.Child.PID || now.Foreground.PID != p.Foreground.PID || now.Group != p.Group {
							return errViewerChanged
						}
						return nil
					},
					Confirm: func(viewerPID int) error {
						after, current, err := t.pickerSnapshot()
						if err != nil || current != src || after.instance != before.instance {
							return errors.New("Tern split handoff not confirmed; inspect split before retrying")
						}
						_, b := after.shownBlock()
						if b.PIP.Owner != origin {
							return errors.New("Tern split handoff not confirmed; inspect split before retrying")
						}
						now := t.managedProcess(origin)
						if now.Child.PID != p.Child.PID || now.Foreground.PID != viewerPID || now.Group != viewerPID {
							return errors.New("Tern split viewer not confirmed; inspect split before retrying")
						}
						return nil
					},
				})
				if handled {
					return err
				}
			}
		}
	}
	return t.createManagedTab(before, src, visit, direct)
}

func (t ternMux) createManagedTab(before *ternSnapshot, src ternResult, visit *popupVisit, direct bool) error {
	argv, owner := visit.argv, visit.owner
	host := visit.host
	run := visit.run
	if err := visit.checkCreation(); err != nil {
		return err
	}
	dir, err := os.Getwd()
	if err != nil {
		return err
	}
	// Tern supplies the new block's own native identity. Restore the caller's
	// AX directories, not the daemon's, and never pass along launcher markers.
	args := []string{"tab", ternID(src.Session), "--cwd", dir, "--", "/usr/bin/env",
		"AX_ORIGIN_TERN_PANE=", "TMUX=", "TMUX_PANE=", "AX_SESSION_ID=", "AX_MANAGED_RUN_ID="}
	for _, key := range []string{"HOME", "AX_CONFIG", "XDG_CONFIG_HOME", "XDG_STATE_HOME"} {
		args = append(args, key+"="+os.Getenv(key))
	}
	for _, key := range []string{"AX_TERN_NATIVE_CHAT", "TERN_TSP"} {
		if val, ok := os.LookupEnv(key); ok {
			args = append(args, key+"="+val)
		}
	}
	if host.Name == "" {
		args = append(args, "AX_PENDING_VISIT="+run)
	} else {
		args = append(args, "TERM=xterm-256color")
	}
	dst, err := t.action("new", append(args, argv...)...)
	if err != nil {
		return fmt.Errorf("Tern launch not confirmed; inspect tabs before retrying: %w", err)
	}
	if dst.Session != src.Session || before.ids[dst.Tab] || before.ids[dst.Block] || dst.Tab == dst.Block {
		return errors.New("Tern did not confirm a fresh Location; inspect tabs before retrying")
	}
	pid := waitPopupExec(argv, func() (int, int) {
		p := t.managedProcess(dst.Block)
		if p.Group > 1 && p.Group != p.Child.PID {
			return 0, 0
		}
		if p.Group <= 1 {
			return p.Child.PID, 0
		}
		return p.Child.PID, p.Foreground.PID
	})
	if pid <= 1 || slices.Contains(owner.Clients, pid) {
		return fmt.Errorf("cannot verify viewer in new Tern tab %d; inspect before retrying", dst.Tab)
	}
	if err := visit.waitClient(pid); err != nil {
		return fmt.Errorf("inspect new Tern tab %d before retrying: %w", dst.Tab, err)
	}
	// The new tab starts hidden. Never steal focus back if the picker moved,
	// lost focus or was replaced while the viewer was joining.
	valid := func(s *ternSnapshot) bool {
		return s.instance == before.instance && s.managedTab(dst) && t.managedPID(dst.Block) == pid && slices.Equal(processArgvFn(pid), argv)
	}
	checkSnap := t.pickerSnapshot
	if direct {
		checkSnap = t.directSnapshot
	}
	ready, current, err := checkSnap()
	if err != nil || current != src || !valid(ready) {
		return fmt.Errorf("Tern picker or viewer changed; inspect tab %d before retrying", dst.Tab)
	}
	if err := t.blockAction("focus", ternID(dst.Block)); err != nil {
		return fmt.Errorf("inspect new Tern tab %d before retrying: %w", dst.Tab, err)
	}
	after, err := t.snapshot()
	if err != nil {
		return fmt.Errorf("inspect new Tern tab %d before retrying: %w", dst.Tab, err)
	}
	if shown, _ := after.shownBlock(); shown != dst || !valid(after) {
		return fmt.Errorf("Tern focus not confirmed; inspect tab %d before retrying", dst.Tab)
	}
	return visit.confirm(pid, pid)
}
