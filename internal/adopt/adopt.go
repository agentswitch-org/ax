package adopt

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/agentswitch-org/ax/internal/config"
	_ "github.com/agentswitch-org/ax/internal/harness"
	"github.com/agentswitch-org/ax/internal/live"
	"github.com/agentswitch-org/ax/internal/meta"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/session"
)

var codexLoadedThreadsFn func() []live.CodexLoadedThread

func fetchCodexLoadedThreads(fresh bool) []live.CodexLoadedThread {
	if codexLoadedThreadsFn != nil {
		return codexLoadedThreadsFn()
	}
	cfg, err := config.Load()
	if err != nil {
		return nil
	}
	if fresh {
		return live.CodexLoadedThreadsFresh(cfg.Harnesses)
	}
	return live.CodexLoadedThreads(cfg.Harnesses)
}

func sameCleanPath(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	ca, cb := filepath.Clean(a), filepath.Clean(b)
	if ca == cb {
		return true
	}
	ra, errA := filepath.EvalSymlinks(ca)
	rb, errB := filepath.EvalSymlinks(cb)
	return errA == nil && errB == nil && ra == rb
}

// matchCodexLoadedThread links a shared-daemon Codex pane using its own TUI
// footer thread title + working directory against the daemon's currently loaded
// thread list. Returns a thread ID only when strictly unique.
func matchCodexLoadedThread(threads []live.CodexLoadedThread, cwd, title string) string {
	return matchCodexLoadedThreadCandidates(threads, cwd, []string{title})
}

func matchCodexLoadedThreadCandidates(threads []live.CodexLoadedThread, cwd string, titles []string) string {
	if cwd == "" || len(titles) == 0 || len(threads) == 0 {
		return ""
	}
	positiveIDs := map[string]bool{}
	conflictIDs := map[string]bool{}
	var matched string
	for _, title := range titles {
		if title == "" {
			continue
		}
		for _, t := range threads {
			if t.Name != "" && t.Name == title && sameCleanPath(t.Cwd, cwd) {
				positiveIDs[t.ID] = true
				conflictIDs[t.ID] = true
				matched = t.ID
			}
		}
		var prefix string
		if cut, ok := strings.CutSuffix(title, "…"); ok {
			prefix = cut
		} else if cut, ok := strings.CutSuffix(title, "..."); ok {
			prefix = cut
		}
		nRunes := utf8.RuneCountInString(prefix)
		if nRunes == 0 {
			continue
		}
		for _, t := range threads {
			if t.Name != "" && strings.HasPrefix(t.Name, prefix) && sameCleanPath(t.Cwd, cwd) {
				conflictIDs[t.ID] = true
				if nRunes >= 6 {
					positiveIDs[t.ID] = true
					matched = t.ID
				}
			}
		}
	}
	if len(positiveIDs) == 1 && len(conflictIDs) == 1 {
		return matched
	}
	return ""
}

const slack = 10 * time.Second

func Match(panes []mux.Pane, sessions []session.Session, located map[string]string, harnesses map[string]bool, procStart func(pid int) time.Time) map[string]mux.Pane {
	indexed := make(map[string]bool, len(sessions))
	for _, s := range sessions {
		if s.Host == "" && s.LivePane == "" && !s.Subagent && !s.NonAgent {
			indexed[session.Key(s)] = true
		}
	}
	resolvedKey := map[string]bool{}
	resolvedLoc := map[string]bool{}
	for k, loc := range located {
		resolvedKey[k] = true
		if indexed[k] {
			resolvedLoc[loc] = true
		}
	}

	byDir := map[string][]session.Session{}
	for _, s := range slices.Backward(sessions) {
		key := session.Key(s)
		if s.Host != "" || s.LivePane != "" || s.Subagent || s.NonAgent || s.Harness == "grok" || cmp.Or(s.Format, s.Harness) == "omp" || resolvedKey[key] {
			continue
		}
		resolvedKey[key] = true
		if s.Dir == "" || s.Created.IsZero() {
			continue
		}
		byDir[s.Dir] = append(byDir[s.Dir], s)
	}

	claims := map[string]int{}
	pane := map[string]mux.Pane{}
	for _, p := range panes {
		hasIndexedTag := (p.SessionID != "" && (indexed[p.SessionID] || strings.Contains(p.SessionID, "/"))) ||
			(p.Tag != "" && (indexed[p.Tag] || strings.Contains(p.Tag, "/")))
		if p.CodexOpenElsewhere || p.Agent != "" || hasIndexedTag || p.Cwd == "" || resolvedLoc[p.Locator] || !runsHarness(p, harnesses) {
			continue
		}
		paneHarness := p.Harness(harnesses)
		if paneHarness == "grok" || paneHarness == "omp" {
			continue
		} // A directory cannot identify the current conversation.
		// OpenCode tabs can change without changing the PID or directory.
		if paneHarness == "opencode" {
			continue
		}
		t0 := procStart(p.PID)
		if t0.IsZero() {
			continue
		}
		var only session.Session
		n := 0
		for _, s := range byDir[p.Cwd] {
			if !sameAdoptHarness(paneHarness, s) {
				continue
			}
			if s.Created.After(t0.Add(-slack)) {
				only = s
				n++
			}
		}
		if n != 1 {
			continue
		}
		k := session.Key(only)
		claims[k]++
		pane[k] = p
	}

	out := map[string]mux.Pane{}
	for k, n := range claims {
		if n == 1 {
			out[k] = pane[k]
		}
	}
	return out
}

func Locators(mx mux.Multiplexer, sessions []session.Session, harnesses map[string]bool) map[string]string {
	loc, _, _ := Snapshot(mx, sessions, harnesses)
	return loc
}

func Snapshot(mx mux.Multiplexer, sessions []session.Session, harnesses map[string]bool) (map[string]string, *mux.Inventory, error) {
	if mx == nil || !mx.Active() {
		return nil, nil, nil
	}
	var panes []mux.Pane
	var inventory *mux.Inventory
	var err error
	if inspector, ok := mx.(mux.Inspector); ok {
		var inv mux.Inventory
		inv, err = inspector.Inventory()
		inventory = &inv
		panes = inv.Panes
	} else {
		panes = mx.Panes()
	}
	return snapshotFromInventory(panes, inventory, err, sessions, harnesses)
}

func snapshotFromInventory(panes []mux.Pane, inventory *mux.Inventory, err error, sessions []session.Session, harnesses map[string]bool) (map[string]string, *mux.Inventory, error) {
	for i, p := range panes {
		if mux.IsOMPPane(p) && p.SessionID != "" && !mux.VerifiedOMP(p, p.SessionID) {
			panes[i].SessionID, panes[i].SessionVerified = "", false
		}
	}
	loc := mux.Live(panes)
	for k, p := range Match(panes, sessions, loc, harnesses, live.ProcessStartedAt) {
		loc[k] = p.Locator
		if inventory != nil {
			inventory.Associate(p, k)
		}
	}
	return loc, inventory, err
}

func Discover(mx mux.Multiplexer, sessions []session.Session, names map[string]bool) ([]session.Session, map[string]string, *mux.Inventory, error) {
	loc, inv, err := Snapshot(mx, sessions, names)
	if inv == nil || err != nil {
		return sessions, loc, inv, err
	}
	return reconcile(mx, sessions, names, inv, loc), loc, inv, nil
}

// DiscoverWithInventory runs the same matching and screen reconciliation as
// Discover using a mux.Inventory fetched concurrently with session.Index.
func DiscoverWithInventory(mx mux.Multiplexer, sessions []session.Session, names map[string]bool, inv *mux.Inventory, invErr error) ([]session.Session, map[string]string, *mux.Inventory, error) {
	if mx == nil || !mx.Active() {
		return sessions, nil, nil, nil
	}
	if inv == nil && invErr == nil {
		return Discover(mx, sessions, names)
	}
	var panes []mux.Pane
	if inv != nil {
		panes = inv.Panes
	}
	loc, inventory, err := snapshotFromInventory(panes, inv, invErr, sessions, names)
	if inventory == nil || err != nil {
		return sessions, loc, inventory, err
	}
	return reconcile(mx, sessions, names, inventory, loc), loc, inventory, nil
}

// ReconcileHostRows joins asynchronous host reports to the same local pane
// snapshot as the picker. No mux RPC or screen reads on the UI thread. A
// transport-only row is replaced by the indexed host/ID, not added beside it.
func ReconcileHostRows(sessions []session.Session, names map[string]bool, snapshot mux.Inventory) ([]session.Session, map[string]string, *mux.Inventory) {
	loc := mux.Live(snapshot.Panes)
	for key, p := range snapshot.LiveSessions {
		if !IsNativeID(key) {
			loc[key] = p.Locator
		}
	}
	return reconcile(nil, sessions, names, &snapshot, loc), loc, &snapshot
}

func reconcile(mx mux.Multiplexer, sessions []session.Session, names map[string]bool, inv *mux.Inventory, loc map[string]string) []session.Session {
	indexed := map[string]int{}
	rows := make([]session.Session, 0, len(sessions))
	for _, s := range sessions {
		if s.LivePane == "" && !s.NonAgent {
			rows = append(rows, s)
			indexed[session.Key(s)] = len(rows) - 1
		}
	}
	claimed := map[string]string{}
	for key, locator := range loc {
		if _, ok := indexed[key]; ok {
			claimed[locator] = key
		}
	}
	// If the same physical pane ID appears in multiple tmux sessions (e.g. a
	// linked window), never synthesize a duplicate live Session for it once it
	// is already claimed by an indexed Session or another native entry.
	claimedPaneID := map[string]string{}
	for _, p := range inv.Panes {
		if p.ID == "" {
			continue
		}
		if key := claimed[p.Locator]; key != "" && claimedPaneID[p.ID] == "" {
			claimedPaneID[p.ID] = key
		}
	}
	inv.LiveSessions = map[string]mux.Pane{}
	hasLocalCodex := false
	for _, s := range rows {
		if s.Host == "" && !s.Subagent && (cmp.Or(s.Format, s.Harness) == "codex" || mux.IsCodexHarnessName(s.Harness)) {
			hasLocalCodex = true
			break
		}
	}

	type screenTask struct {
		paneIndex int
		pane      mux.Pane
		cacheKey  string
		parser    string
		changed   time.Time
	}
	var screenTasks []screenTask
	var paneMetaIDs []string
	needCodexLoaded := false
	seenTaskPaneID := map[string]bool{}
	for paneIndex, p := range inv.Panes {
		name := p.Harness(names)
		isCodex := isCodexPane(p, names)
		if name == "" && isCodex {
			name = "codex"
		}
		key := claimed[p.Locator]
		if name == "" && key == "" || p.Target() == "" || p.Locator == "" || p.Location.WindowID == "" {
			continue
		}
		if key == "" && p.ID != "" && (claimedPaneID[p.ID] != "" || seenTaskPaneID[p.ID]) {
			continue
		}
		if key == "" {
			if p.ID != "" {
				seenTaskPaneID[p.ID] = true
			}
			if p.SessionID != "" {
				paneMetaIDs = append(paneMetaIDs, p.SessionID)
			}
			paneMetaIDs = append(paneMetaIDs, nativeID(inv.Scope, p, name))
		}
		screenHarness := name
		if isCodex {
			screenHarness = "codex"
		} else if p.Agent == "ssh" && p.Tag == p.SessionID && strings.Contains(p.SessionID, "/") {
			screenHarness = "codex"
		}
		changed := p.StatusAt
		if i, found := indexed[key]; found {
			s := rows[i]
			for _, at := range []time.Time{s.TurnAt, s.TranscriptAt, s.Last} {
				if at.After(changed) {
					changed = at
				}
			}
		}
		needScreen := screenHarness == "codex" || screenHarness == "pi"
		needNativeHash := key == "" && p.StatusAt.IsZero() && !p.OutputAt.IsZero()
		if mx != nil && (needScreen || needNativeHash) {
			parser := "native"
			if needScreen {
				parser = screenHarness
				if p.Agent == "ssh" {
					parser = "ssh"
				}
			}
			if parser == "codex" && hasLocalCodex && p.Cwd != "" {
				needCodexLoaded = true
			}
			screenTasks = append(screenTasks, screenTask{
				paneIndex: paneIndex,
				pane:      p,
				cacheKey:  nativeID(inv.Scope, p, name) + ":" + p.SessionID,
				parser:    parser,
				changed:   changed,
			})
		}
	}

	samples := make(map[int]modelSample, len(screenTasks))
	var codexLoaded []live.CodexLoadedThread
	codexLoadedFetched := false
	if len(screenTasks) > 0 {
		results := make([]modelSample, len(screenTasks))
		var wg sync.WaitGroup
		if needCodexLoaded {
			codexLoadedFetched = true
			wg.Go(func() {
				codexLoaded = fetchCodexLoadedThreads(false)
			})
		}
		if len(screenTasks) == 1 {
			t := screenTasks[0]
			results[0] = sampleScreen(mx, t.cacheKey, t.pane, t.parser, t.changed)
		} else {
			sem := make(chan struct{}, min(8, len(screenTasks)))
			for ti, t := range screenTasks {
				wg.Go(func() {
					sem <- struct{}{}
					defer func() { <-sem }()
					results[ti] = sampleScreen(mx, t.cacheKey, t.pane, t.parser, t.changed)
				})
			}
		}
		wg.Wait()
		for ti, t := range screenTasks {
			samples[t.paneIndex] = results[ti]
		}
	}
	locked := make(map[string]bool)
	for i, sample := range samples {
		if sample.lockedElsewhere {
			locked[nativeID(inv.Scope, inv.Panes[i], "codex")] = true
		}
	}
	for i := range inv.Panes {
		p := &inv.Panes[i]
		if !p.CodexOpenElsewhere && (len(locked) == 0 || !locked[nativeID(inv.Scope, *p, "codex")]) {
			continue
		}
		p.CodexOpenElsewhere = true
		p.SessionVerified = false
		id := cmp.Or(claimed[p.Locator], p.SessionID, p.Tag)
		if loc[id] == p.Locator {
			delete(loc, id)
		}
		delete(claimed, p.Locator)
		delete(claimedPaneID, p.ID)
		inv.Disassociate(*p, id)
		p.SessionID, p.Tag = "", ""
	}
	md := meta.LoadForIDs(paneMetaIDs)

	seenNativePaneID := map[string]bool{}
	type screenObs struct {
		pane   mux.Pane
		oldKey string
	}
	screenByPaneID := map[string]screenObs{}
	for paneIndex, p := range inv.Panes {
		if p.CodexOpenElsewhere {
			continue
		}
		name := p.Harness(names)
		isCodex := isCodexPane(p, names)
		if name == "" && isCodex {
			name = "codex"
		}
		key := claimed[p.Locator]
		if name == "" && key == "" || p.Target() == "" || p.Locator == "" || p.Location.WindowID == "" {
			continue
		}
		if key == "" && p.ID != "" && (claimedPaneID[p.ID] != "" || seenNativePaneID[p.ID]) {
			continue
		}
		// A verified SSH attach may be carrying a Codex TUI whose remote AX
		// predates model-change events. Keep observations on this inventory
		// so an asynchronous host report need not read a screen on the UI thread.
		screenHarness := name
		if isCodex {
			screenHarness = "codex"
		} else if p.Agent == "ssh" && p.Tag == p.SessionID && strings.Contains(p.SessionID, "/") {
			screenHarness = "codex" // the parser requires Codex's own TUI controls
		}
		changed := p.StatusAt
		if i, found := indexed[key]; found {
			s := rows[i]
			for _, at := range []time.Time{s.TurnAt, s.TranscriptAt, s.Last} {
				if at.After(changed) {
					changed = at
				}
			}
		}
		if sample, sampled := samples[paneIndex]; sampled {
			origKey := key
			parser := screenHarness
			if p.Agent == "ssh" {
				parser = "ssh"
			}
			// A bare Codex client may share a daemon with other panes in this
			// directory. Prefer its native thread-id footer, or match its exact
			// footer thread title + cwd against a strictly unique loaded daemon
			// thread. Never choose a thread by recency, cwd or model alone.
			resolvedID := sample.threadID
			if parser == "codex" && !p.SessionVerified && resolvedID == "" && len(sample.threadTitles) > 0 && p.Cwd != "" && hasLocalCodex {
				if !codexLoadedFetched {
					codexLoaded = fetchCodexLoadedThreads(false)
					codexLoadedFetched = true
				}
				resolvedID = matchCodexLoadedThreadCandidates(codexLoaded, p.Cwd, sample.threadTitles)
			}
			if parser == "codex" && sample.hasScreen {
				p.ScreenObserved = true
				p.ScreenThreadID = resolvedID
			}
			if parser == "codex" && resolvedID != "" && resolvedID != key {
				if old := key; old != "" {
					if loc[old] == p.Locator {
						delete(loc, old)
					}
					if inv.Windows != nil {
						inv.Disassociate(p, old)
					}
					key = ""
				}
				if p.SessionID != resolvedID {
					p.SessionID = ""
					p.SessionVerified = false
				}
				if idx, ok := indexed[resolvedID]; ok {
					s := rows[idx]
					if s.Host == "" && (cmp.Or(s.Format, s.Harness) == "codex" || mux.IsCodexHarnessName(s.Harness)) && !s.Subagent && (loc[s.ID] == "" || loc[s.ID] == p.Locator) {
						key = s.ID
						p.SessionID = key
						loc[key] = p.Locator
						if inv.Windows != nil {
							inv.Associate(p, key)
						}
					}
				}
			}
			p.ScreenAt = sample.at
			p.ScreenModel, p.ScreenInput, p.ScreenContext = sample.model, sample.input, sample.context
			if sample.working {
				p.ScreenWorkingAt = sample.at
			} else {
				p.ScreenWorkingAt = time.Time{}
			}
			inv.Panes[paneIndex] = p
			if p.ID != "" && p.ScreenObserved {
				screenByPaneID[p.ID] = screenObs{pane: p, oldKey: origKey}
			}
		}
		if !p.ScreenAt.IsZero() && p.ScreenAt.Before(changed) {
			p.ScreenModel, p.ScreenContext, p.ScreenInput, p.ScreenWorkingAt = "", "", false, time.Time{}
		}
		if key == "" {
			key = nativeID(inv.Scope, p, name)
			title := strings.Map(func(r rune) rune {
				if unicode.IsControl(r) {
					return ' '
				}
				return r
			}, cmp.Or(p.AgentName, p.Location.Window, name))
			// Only an unlinked live Session uses terminal output as its clock.
			// When a ScreenReader is available and there is no structured StatusAt,
			// hold the timestamp steady across identical-screen redraws (e.g. cursor
			// blinks or idle status ticks in TUIs like Muse).
			lastAt := cmp.Or(p.StatusAt, p.OutputAt)
			if p.StatusAt.IsZero() {
				if sample, ok := samples[paneIndex]; ok && sample.hasScreen {
					lastAt = resolveNativeActivity(key, sample.screenHash, p.OutputAt)
				}
			}
			rowHarness := name
			if name == "ssh" {
				rowHarness = inferSSHPaneHarness(p, names)
			}
			row := session.Session{Details: session.Details{ID: key, Harness: rowHarness, Dir: p.Cwd, Title: title + " · " + p.Locator, Last: lastAt}, LivePane: p.Target()}
			row.ArchiveOwner = paneArchiveOwner(p)
			if name == screenHarness || isCodex || (name == "ssh" && rowHarness == screenHarness) {
				row.Model = p.ScreenModel
			}
			// A routed launch records the visit under its UUID even before
			// the first save. The pane handle can outlive /new.
			openedKey := key
			if p.SessionVerified && p.SessionID != "" {
				openedKey = p.SessionID
			}
			row.LastOpened = meta.OpenedAt(openedKey)
			if p.AgentName != "" {
				row.Name = title
			}
			routed, hasRoute := md[p.SessionID]
			if hasRoute {
				row.ApplyMeta(routed)
			}
			if m, ok := md[key]; ok {
				// A verified pre-save UUID can also be edited through the service.
				// Keep the latest archive action, not the latest unrelated rename.
				if cmp.Or(routed.ArchiveEdit, routed.ArchivedAt).After(cmp.Or(m.ArchiveEdit, m.ArchivedAt)) {
					m.Archived, m.ArchivedAt = routed.Archived, routed.ArchivedAt
				}
				row.ApplyMeta(m)
			}
			rows = append(rows, row)
			loc[key] = p.Locator
			if p.ID != "" {
				seenNativePaneID[p.ID] = true
			}
		} else {
			s := &rows[indexed[key]]
			if (s.Harness == screenHarness || (screenHarness == "codex" && (s.Format == "codex" || mux.IsCodexHarnessName(s.Harness)))) && p.ScreenModel != "" {
				if s.Model != p.ScreenModel {
					s.CtxTok, s.CtxWindow = 0, 0
				}
				s.Model = p.ScreenModel
			}
		}
		inv.LiveSessions[key] = p
	}
	if len(screenByPaneID) > 0 {
		for i := range inv.Panes {
			p := inv.Panes[i]
			if p.ID == "" || p.ScreenObserved {
				continue
			}
			obs, ok := screenByPaneID[p.ID]
			if !ok {
				continue
			}
			oldSID := p.SessionID
			p.ScreenObserved = obs.pane.ScreenObserved
			p.ScreenThreadID = obs.pane.ScreenThreadID
			p.ScreenAt = obs.pane.ScreenAt
			p.ScreenModel = obs.pane.ScreenModel
			p.ScreenInput = obs.pane.ScreenInput
			p.ScreenContext = obs.pane.ScreenContext
			p.ScreenWorkingAt = obs.pane.ScreenWorkingAt
			if obs.pane.SessionID != oldSID {
				if oldSID != "" && inv.Windows != nil {
					inv.Disassociate(p, oldSID)
				}
				p.SessionID = obs.pane.SessionID
				p.SessionVerified = obs.pane.SessionVerified
				if p.SessionID != "" && inv.Windows != nil {
					inv.Associate(p, p.SessionID)
				}
			}
			inv.Panes[i] = p
		}
	}
	return rows
}

func inferSSHPaneHarness(p mux.Pane, names map[string]bool) string {
	win := strings.TrimSpace(p.Location.Window)
	if win != "" {
		// view.WindowTitle formats remote windows as "[prefix]host:dir·harness"
		// and Service.Launch formats them as "host:harness:dir".
		if i := strings.LastIndex(win, "·"); i >= 0 {
			cand := strings.TrimSpace(win[i+len("·"):])
			if names[cand] {
				return cand
			}
		}
		for _, part := range strings.Split(win, ":") {
			cand := strings.TrimSpace(part)
			if names[cand] {
				return cand
			}
		}
	}
	return ""
}

// The pane handle includes the mux, target, harness and PID, but can survive
// a conversation switch or PID reuse. Scope visibility to this observation
// without changing the handle used for focus or following a route to a UUID.
func paneArchiveOwner(p mux.Pane) string {
	start := live.ProcessStartedAt(p.PID)
	digest := sha256.Sum256([]byte(fmt.Sprintf("%s\x00%s\x00%s", start.UTC().Format(time.RFC3339Nano), p.SessionID, p.ScreenThreadID)))
	return hex.EncodeToString(digest[:12])
}

func nativeID(scope string, p mux.Pane, name string) string {
	digest := sha256.Sum256([]byte(fmt.Sprintf("%s\x00%s\x00%s\x00%s\x00%d", scope, p.Location.Instance, p.Target(), name, p.PID)))
	return fmt.Sprintf("pane-%x", digest[:12])
}

func IsNativeID(key string) bool {
	value, ok := strings.CutPrefix(key, "pane-")
	if !ok || len(value) != 24 {
		return false
	}
	_, err := hex.DecodeString(value)
	return err == nil
}

func NativePane(inv *mux.Inventory, key string, names map[string]bool) (mux.Pane, error) {
	if inv != nil {
		for _, p := range inv.Panes {
			name := p.Harness(names)
			if !p.CodexOpenElsewhere && name != "" && p.Location.WindowID != "" && nativeID(inv.Scope, p, name) == key {
				return p, nil
			}
		}
	}
	return mux.Pane{}, fmt.Errorf("Session is no longer running at this Location")
}

func FocusNative(mx mux.Multiplexer, key string, names map[string]bool) error {
	p, inv, err := resolveNativePane(mx, nil, key, names)
	if err != nil {
		return err
	}
	return mux.FocusSession(mx, inv, p.Target())
}

func ReadNativeScreen(mx mux.Multiplexer, inventory *mux.Inventory, key string, names map[string]bool) (mux.Pane, string, error) {
	reader, ok := mx.(mux.ScreenReader)
	if !ok {
		return mux.Pane{}, "", fmt.Errorf("this adapter cannot read a Session screen")
	}
	p, _, err := resolveNativePane(mx, inventory, key, names)
	if err != nil {
		return mux.Pane{}, "", err
	}
	if text, handled, err := mux.ReadTernSurface(context.Background(), mx, p); handled {
		return p, text, err
	}
	text, err := reader.ReadScreen(p.Target())
	return p, text, err
}

func resolveNativePane(mx mux.Multiplexer, inventory *mux.Inventory, key string, names map[string]bool) (mux.Pane, *mux.Inventory, error) {
	if inventory == nil {
		inspector, ok := mx.(mux.Inspector)
		if !ok || !mx.Active() {
			return mux.Pane{}, nil, fmt.Errorf("Session requires its original Location")
		}
		inv, err := inspector.Inventory()
		if err != nil {
			return mux.Pane{}, nil, err
		}
		inventory = &inv
	}
	p, err := NativePane(inventory, key, names)
	return p, inventory, err
}

func isCodexPane(p mux.Pane, names map[string]bool) bool {
	return mux.IsCodexPane(p, names)
}

func CodexScreenThreadID(mx mux.Multiplexer, p mux.Pane, names map[string]bool) (string, error) {
	if !isCodexPane(p, names) {
		return "", nil
	}
	reader, ok := mx.(mux.ScreenReader)
	if !ok {
		return "", nil
	}
	text, err := reader.ReadScreen(p.Target())
	if err != nil {
		return "", err
	}
	sample := codexScreen(text)
	if sample.lockedElsewhere {
		return "", mux.ErrSessionInUse
	}
	resolvedID := sample.threadID
	if !p.SessionVerified && resolvedID == "" && len(sample.threadTitles) > 0 && p.Cwd != "" {
		resolvedID = matchCodexLoadedThreadCandidates(fetchCodexLoadedThreads(true), p.Cwd, sample.threadTitles)
	}
	return resolvedID, nil
}

func VerifyCodexScreenText(text, cwd, wantID string) bool {
	if text == "" || wantID == "" {
		return false
	}
	sample := codexScreen(text)
	resolvedID := sample.threadID
	if resolvedID == "" && len(sample.threadTitles) > 0 && cwd != "" {
		resolvedID = matchCodexLoadedThreadCandidates(fetchCodexLoadedThreads(true), cwd, sample.threadTitles)
	}
	return resolvedID == wantID
}

func VerifyPaneSession(mx mux.Multiplexer, p mux.Pane, expectedID string, names map[string]bool) error {
	if expectedID == "" {
		return nil
	}
	if p.Shell() {
		return fmt.Errorf("session %q: pane foreground is a shell (%s), not the harness", expectedID, p.Cmd)
	}
	if p.Cmd != "" && !mux.PaneCmdMayOwnTag(p, names) {
		return fmt.Errorf("session %q: pane is running %q, not the expected harness", expectedID, p.Cmd)
	}
	if isCodexPane(p, names) {
		if _, ok := mx.(mux.ScreenReader); ok {
			resolvedID, err := CodexScreenThreadID(mx, p, names)
			if err != nil {
				return fmt.Errorf("session %q: cannot read codex screen to verify active thread: %w", expectedID, err)
			}
			if resolvedID != "" {
				if resolvedID != expectedID {
					return fmt.Errorf("session %q: codex pane switched to %q before input delivery", expectedID, resolvedID)
				}
				return nil
			}
		}
		if p.SessionVerified && p.SessionID == expectedID {
			return nil
		}
		return fmt.Errorf("session %q: %w", expectedID, mux.ErrThreadUnverified)
	}
	if mux.IsOMPPane(p) && !mux.VerifiedOMP(p, expectedID) {
		return fmt.Errorf("omp has not confirmed Session %q", expectedID)
	}
	if p.SessionID == "" {
		if mux.IsOpenCodePane(p, names) {
			return fmt.Errorf("session %q: opencode pane is no longer on that session", expectedID)
		}
		return fmt.Errorf("session %q: pane has no verified session identity", expectedID)
	}
	if p.SessionID != expectedID {
		return fmt.Errorf("session %q: pane switched to %q before input delivery", expectedID, p.SessionID)
	}
	return nil
}

func CloseSessionPane(mx mux.Multiplexer, orig mux.Pane, id string, names map[string]bool) error {
	if IsNativeID(id) {
		id = orig.SessionID
	}
	return mux.CloseChecked(mx, orig.ID, id, func(p mux.Pane) error {
		if p.ID != orig.ID || p.Location.Key() != orig.Location.Key() || p.PID != orig.PID || p.Cmd != orig.Cmd || p.SessionID != orig.SessionID {
			return fmt.Errorf("Session changed before close")
		}
		return VerifyPaneSession(mx, p, id, names)
	})
}

func VerifyNativePane(mx mux.Multiplexer, orig mux.Pane, origCodexScreenID string, cur mux.Pane, names map[string]bool) error {
	if cur.Shell() {
		return fmt.Errorf("pane foreground is a shell (%s), not the expected harness", cur.Cmd)
	}
	if cur.Cmd != "" && !mux.PaneCmdMayOwnTag(cur, names) {
		return fmt.Errorf("pane is running %q, not the expected harness", cur.Cmd)
	}
	if cur.ID != orig.ID || cur.Target() != orig.Target() ||
		cur.Location.Instance != orig.Location.Instance ||
		cur.Location.SessionID != orig.Location.SessionID ||
		cur.Location.WindowID != orig.Location.WindowID {
		return fmt.Errorf("native pane moved or changed before input delivery")
	}
	if cur.Tag != orig.Tag {
		return fmt.Errorf("native pane switched to another session before input delivery")
	}
	sessionChanged := cur.SessionID != orig.SessionID || cur.SessionVerified != orig.SessionVerified
	if sessionChanged && !(isCodexPane(cur, names) && origCodexScreenID != "" && !orig.SessionVerified && !cur.SessionVerified && orig.SessionID == "" && cur.SessionID == orig.Tag) {
		return fmt.Errorf("native pane switched to another session before input delivery")
	}
	if origHarness := orig.Harness(names); origHarness != "" && cur.Harness(names) != origHarness {
		return fmt.Errorf("native pane switched harness from %q to %q before input delivery", origHarness, cur.Harness(names))
	}
	if cur.Cmd != orig.Cmd || (orig.PID > 0 && cur.PID != orig.PID) {
		return fmt.Errorf("native pane process changed before input delivery")
	}
	if isCodexPane(cur, names) {
		if _, ok := mx.(mux.ScreenReader); ok {
			curScreenID, err := CodexScreenThreadID(mx, cur, names)
			if err != nil {
				return fmt.Errorf("cannot verify native codex screen before input delivery: %w", err)
			}
			if origCodexScreenID != "" {
				if curScreenID != origCodexScreenID && !(curScreenID == "" && cur.SessionVerified && cur.SessionID == origCodexScreenID) {
					return fmt.Errorf("native codex pane no longer displays thread %q before input delivery", origCodexScreenID)
				}
			} else if curScreenID != "" && curScreenID != orig.SessionID {
				return fmt.Errorf("native codex pane switched to thread %q before input delivery", curScreenID)
			}
		}
	}
	return nil
}

func runsHarness(p mux.Pane, names map[string]bool) bool { return p.Harness(names) != "" }

func sameAdoptHarness(paneHarness string, s session.Session) bool {
	if paneHarness == "" {
		return false
	}
	if s.Harness == "" && s.Format == "" {
		return true
	}
	if paneHarness == s.Harness || (s.Format != "" && paneHarness == s.Format) {
		return true
	}
	if (paneHarness == "agy" || paneHarness == "antigravity") &&
		(s.Harness == "agy" || s.Harness == "antigravity" || s.Format == "antigravity") {
		return true
	}
	return false
}
