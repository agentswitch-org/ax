package adopt

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/agentswitch-org/ax/internal/config"
	_ "github.com/agentswitch-org/ax/internal/harness"
	"github.com/agentswitch-org/ax/internal/live"
	"github.com/agentswitch-org/ax/internal/meta"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/session"
)

func forEachVerifiedFirst(panes []mux.Pane, fn func(mux.Pane)) {
	for _, verifiedOnly := range []bool{true, false} {
		for _, p := range panes {
			if !verifiedOnly || p.SessionVerified {
				fn(p)
			}
		}
	}
}

func liveLocators(panes []mux.Pane) map[string]string {
	located := make(map[string]string, len(panes))
	forEachVerifiedFirst(panes, func(p mux.Pane) {
		if !p.Dead && !p.CodexOpenElsewhere && p.SessionID != "" && located[p.SessionID] == "" {
			located[p.SessionID] = p.Locator
		}
	})
	return located
}

func sanitizePaneSession(p *mux.Pane, inv *mux.Inventory, names map[string]bool, harnesses []config.Harness) {
	if p.Managed || p.SessionID == "" {
		return
	}
	invalid := p.Dead || p.CodexOpenElsewhere ||
		(mux.IsOMPPane(*p) && !mux.VerifiedOMP(*p, p.SessionID))
	if !invalid && !strings.Contains(p.SessionID, "/") && p.Agent != "ssh" {
		if p.Shell() || (p.Cmd != "" && len(names) > 0 && !mux.PaneCmdMayOwnTag(*p, names, harnesses)) {
			invalid = true
		}
	}
	if !invalid {
		return
	}
	old := p.SessionID
	p.SessionID, p.SessionVerified = "", false
	if inv != nil {
		inv.Disassociate(*p, old)
	}
}

func Locators(mx mux.Multiplexer, sessions []session.Session, harnesses map[string]bool) map[string]string {
	loc, _, _ := Snapshot(mx, sessions, harnesses)
	return loc
}

func Snapshot(mx mux.Multiplexer, sessions []session.Session, names map[string]bool) (map[string]string, *mux.Inventory, error) {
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
	return snapshotFromInventory(panes, inventory, err, sessions, names)
}

func snapshotFromInventory(panes []mux.Pane, inventory *mux.Inventory, err error, sessions []session.Session, names map[string]bool) (map[string]string, *mux.Inventory, error) {
	harnesses := inventory.Harnesses()
	for i := range panes {
		sanitizePaneSession(&panes[i], inventory, names, harnesses)
	}
	loc := liveLocators(panes)
	alignManaged(panes, inventory, sessions, loc)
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
	loc := liveLocators(snapshot.Panes)
	for key, p := range snapshot.LiveSessions {
		if !IsNativeID(key) && !p.Dead && !p.CodexOpenElsewhere {
			loc[key] = p.Locator
		}
	}
	return reconcile(nil, sessions, names, &snapshot, loc), loc, &snapshot
}

type paneReconcileInfo struct {
	name          string
	isCodex       bool
	key           string
	screenHarness string
	changed       time.Time
}

type reconcileScreenTask struct {
	paneIndex int
	pane      mux.Pane
	cacheKey  string
	parser    string
	changed   time.Time
}

func classifyPaneForReconcile(
	p mux.Pane,
	names map[string]bool,
	harnesses []config.Harness,
	claimed map[string]string,
	indexed map[string]int,
	rows []session.Session,
) (paneReconcileInfo, bool) {
	if p.Dead {
		return paneReconcileInfo{}, false
	}
	name := p.HarnessForConfig(names, harnesses)
	isCodex := mux.IsCodexPaneForConfig(p, names, harnesses)
	if name == "" && isCodex {
		name = "codex"
	}
	key := claimed[p.Locator]
	if name == "" && key == "" || p.Target() == "" || p.Locator == "" || p.Location.WindowID == "" {
		return paneReconcileInfo{}, false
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
	return paneReconcileInfo{
		name:          name,
		isCodex:       isCodex,
		key:           key,
		screenHarness: screenHarness,
		changed:       changed,
	}, true
}

func sampleReconcileScreens(mx mux.Multiplexer, tasks []reconcileScreenTask) map[int]modelSample {
	samples := make(map[int]modelSample, len(tasks))
	if len(tasks) == 0 {
		return samples
	}
	results := make([]modelSample, len(tasks))
	var wg sync.WaitGroup
	if len(tasks) == 1 {
		t := tasks[0]
		results[0] = sampleScreen(mx, t.cacheKey, t.pane, t.parser, t.changed)
	} else {
		sem := make(chan struct{}, min(8, len(tasks)))
		for ti, t := range tasks {
			wg.Go(func() {
				sem <- struct{}{}
				defer func() { <-sem }()
				results[ti] = sampleScreen(mx, t.cacheKey, t.pane, t.parser, t.changed)
			})
		}
	}
	wg.Wait()
	for ti, t := range tasks {
		samples[t.paneIndex] = results[ti]
	}
	return samples
}

func evictCodexOpenElsewhere(inv *mux.Inventory, samples map[int]modelSample, indexed map[string]int, rows []session.Session, loc, claimed, claimedPaneID map[string]string) {
	locked := make(map[string]bool)
	for i, sample := range samples {
		if sample.lockedElsewhere {
			locked[nativeID(inv.Scope, inv.Panes[i], "codex")] = true
		}
	}
	evictedIDs := map[string]bool{}
	for i := range inv.Panes {
		p := &inv.Panes[i]
		if p.Managed || !p.CodexOpenElsewhere && (len(locked) == 0 || !locked[nativeID(inv.Scope, *p, "codex")]) {
			continue
		}
		p.CodexOpenElsewhere = true
		p.SessionVerified = false
		id := cmp.Or(claimed[p.Locator], p.SessionID, p.Tag)
		if id != "" {
			evictedIDs[id] = true
		}
		if loc[id] == p.Locator {
			delete(loc, id)
		}
		delete(claimed, p.Locator)
		delete(claimedPaneID, p.ID)
		inv.Disassociate(*p, id)
		p.SessionID, p.Tag = "", ""
	}
	if len(evictedIDs) == 0 {
		return
	}
	// If a locked-elsewhere duplicate previously shadowed another live pane
	// carrying the same verified/valid SessionID, restore that pane's claim.
	forEachVerifiedFirst(inv.Panes, func(p mux.Pane) {
		if p.Managed || p.Dead || p.CodexOpenElsewhere || p.SessionID == "" || !evictedIDs[p.SessionID] || loc[p.SessionID] != "" {
			return
		}
		if idx, ok := indexed[p.SessionID]; !ok || (rows[idx].Managed && rows[idx].Host == "") {
			return
		}
		loc[p.SessionID] = p.Locator
		claimed[p.Locator] = p.SessionID
		if p.ID != "" && claimedPaneID[p.ID] == "" {
			claimedPaneID[p.ID] = p.SessionID
		}
	})
}

func applyPaneScreenSample(
	p *mux.Pane,
	key *string,
	info paneReconcileInfo,
	harnesses []config.Harness,
	sample modelSample,
	indexed map[string]int,
	rows []session.Session,
	loc, claimed map[string]string,
	inv *mux.Inventory,
) {
	parser := info.screenHarness
	if p.Agent == "ssh" {
		parser = "ssh"
	}
	// Require Codex's explicit native thread-id UUID footer. Never infer
	// ownership from footer title, directory, recency, or model alone.
	resolvedID := sample.threadID
	if parser == "codex" && sample.hasScreen {
		p.ScreenObserved = true
		p.ScreenThreadID = resolvedID
	}
	releaseClaim := func() {
		if old := *key; old != "" {
			if loc[old] == p.Locator {
				delete(loc, old)
			}
			if claimed[p.Locator] == old {
				delete(claimed, p.Locator)
			}
			if inv.Windows != nil {
				inv.Disassociate(*p, old)
			}
			*key = ""
		}
	}
	// A stale/unverified tag on a Codex pane whose live TUI footer is visible
	// without a verifying UUID must not mark a saved Session as owned or hide
	// the explicit native foreground row.
	if parser == "codex" && !p.SessionVerified && resolvedID == "" && sample.hasScreen && (sample.model != "" || len(sample.threadTitles) > 0) && p.Tag != "" && p.SessionID == p.Tag {
		releaseClaim()
		p.SessionID = ""
		p.SessionVerified = false
	}
	if parser == "codex" && resolvedID != "" && resolvedID != *key {
		releaseClaim()
		if p.SessionID != resolvedID {
			p.SessionID = ""
			p.SessionVerified = false
		}
		if idx, ok := indexed[resolvedID]; ok {
			s := rows[idx]
			if s.Host == "" && !s.Managed && (cmp.Or(s.Format, s.Harness) == "codex" || mux.IsCodexHarnessName(s.Harness, harnesses)) && !s.Subagent && (loc[s.ID] == "" || loc[s.ID] == p.Locator) {
				*key = s.ID
				p.SessionID = *key
				loc[*key] = p.Locator
				claimed[p.Locator] = *key
				if inv.Windows != nil {
					inv.Associate(*p, *key)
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
}

func buildUnlinkedNativeRow(
	key string,
	p mux.Pane,
	info paneReconcileInfo,
	sample modelSample,
	hasSample bool,
	names map[string]bool,
	md map[string]meta.Meta,
) session.Session {
	title := replaceControlSpaces(cmp.Or(p.AgentName, p.Location.Window, info.name))
	// Only an unlinked live Session uses terminal output as its clock.
	// When a ScreenReader is available and there is no structured StatusAt,
	// hold the timestamp steady across identical-screen redraws (e.g. cursor
	// blinks or idle status ticks in TUIs like Muse).
	lastAt := cmp.Or(p.StatusAt, p.OutputAt)
	if p.StatusAt.IsZero() && hasSample && sample.hasScreen {
		lastAt = resolveNativeActivity(key, sample.screenHash, p.OutputAt)
	}
	rowHarness := info.name
	if info.name == "ssh" {
		rowHarness = inferSSHPaneHarness(p, names)
	}
	row := session.Session{
		Details:  session.Details{ID: key, Harness: rowHarness, Dir: p.Cwd, Title: title + " · " + p.Locator, Last: lastAt},
		LivePane: p.Target(),
	}
	row.ArchiveOwner = paneArchiveOwner(p)
	if info.name == info.screenHarness || info.isCodex || (info.name == "ssh" && rowHarness == info.screenHarness) {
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
	return row
}

func propagateScreenObservations(inv *mux.Inventory, screenByPaneID map[string]mux.Pane) {
	if len(screenByPaneID) == 0 {
		return
	}
	for i := range inv.Panes {
		p := inv.Panes[i]
		if p.Managed || p.ID == "" || p.ScreenObserved {
			continue
		}
		obs, ok := screenByPaneID[p.ID]
		if !ok {
			continue
		}
		oldSID := p.SessionID
		p.ScreenObserved, p.ScreenThreadID, p.ScreenAt = obs.ScreenObserved, obs.ScreenThreadID, obs.ScreenAt
		p.ScreenModel, p.ScreenInput, p.ScreenContext, p.ScreenWorkingAt = obs.ScreenModel, obs.ScreenInput, obs.ScreenContext, obs.ScreenWorkingAt
		if obs.SessionID != oldSID {
			if oldSID != "" && inv.Windows != nil {
				inv.Disassociate(p, oldSID)
			}
			p.SessionID, p.SessionVerified = obs.SessionID, obs.SessionVerified
			if p.SessionID != "" && inv.Windows != nil {
				inv.Associate(p, p.SessionID)
			}
		}
		inv.Panes[i] = p
	}
}

func reconcile(mx mux.Multiplexer, sessions []session.Session, names map[string]bool, inv *mux.Inventory, loc map[string]string) []session.Session {
	harnesses := inv.Harnesses()
	indexed := map[string]int{}
	var ambiguous map[string]bool
	rows := make([]session.Session, 0, len(sessions))
	for _, s := range sessions {
		if s.LivePane == "" && !s.NonAgent {
			key := session.Key(s)
			if prev, ok := indexed[key]; ok && s.Host == "" && rows[prev].Harness != s.Harness {
				// Runtime and Target maps are keyed by host/ID, not harness.
				// A route here would mark both saved conversations live.
				if ambiguous == nil {
					ambiguous = make(map[string]bool)
				}
				ambiguous[key] = true
			}
			rows = append(rows, s)
			indexed[key] = len(rows) - 1
		}
	}
	// Reject stale or cross-harness SessionIDs on unmanaged panes before
	// building claims so a stale tag never marks the wrong saved Session as
	// owned or hides the true native foreground row.
	rejectedKeys := map[string]bool{}
	for i := range inv.Panes {
		p := &inv.Panes[i]
		sanitizePaneSession(p, inv, names, harnesses)
		if p.Managed || p.SessionID == "" {
			continue
		}
		key := p.SessionID
		idx, ok := indexed[key]
		if !ok {
			continue
		}
		s := rows[idx]
		mismatch := ambiguous[key] || s.Subagent ||
			(s.Host != "") != strings.Contains(key, "/") ||
			(s.Managed && s.Host == "") ||
			(s.Host == "" && p.Agent != "ssh" && s.Harness != "" && p.Agent != s.Harness && !mux.PaneCmdMayOwnHarnessForConfig(*p, s.Harness, names, harnesses))
		if !mismatch {
			continue
		}
		if loc[key] == p.Locator {
			delete(loc, key)
			rejectedKeys[key] = true
		}
		if inv.Windows != nil {
			inv.Disassociate(*p, key)
		}
		p.SessionID, p.SessionVerified = "", false
	}
	if len(rejectedKeys) > 0 {
		forEachVerifiedFirst(inv.Panes, func(p mux.Pane) {
			if !p.Dead && !p.CodexOpenElsewhere && p.SessionID != "" && rejectedKeys[p.SessionID] && loc[p.SessionID] == "" {
				loc[p.SessionID] = p.Locator
			}
		})
	}
	claimed := map[string]string{}
	for key, locator := range loc {
		if i, ok := indexed[key]; ok && !(rows[i].Managed && rows[i].Host == "") {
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
	// A viewer is not a native harness. Keep all its Target associations,
	// but only one representative for consumers that need one locator.
	for _, p := range inv.Panes {
		if !managedViewer(p) {
			continue
		}
		if p.Locator == loc[p.SessionID] && (inv.LiveSessions[p.SessionID].ID == "" || inv.OriginPane == p.Target() && inv.Origin.Key() == p.Location.Key()) {
			inv.LiveSessions[p.SessionID] = p
		}
	}

	var screenTasks []reconcileScreenTask
	var paneMetaIDs []string
	seenTaskPaneID := map[string]bool{}
	for paneIndex, p := range inv.Panes {
		if p.Managed {
			continue
		}
		info, ok := classifyPaneForReconcile(p, names, harnesses, claimed, indexed, rows)
		if !ok {
			continue
		}
		if info.key == "" && p.ID != "" && (claimedPaneID[p.ID] != "" || seenTaskPaneID[p.ID]) {
			continue
		}
		if info.key == "" {
			if p.ID != "" {
				seenTaskPaneID[p.ID] = true
			}
			if p.SessionID != "" {
				paneMetaIDs = append(paneMetaIDs, p.SessionID)
			}
			paneMetaIDs = append(paneMetaIDs, nativeID(inv.Scope, p, info.name))
		}
		needScreen := info.screenHarness == "codex" || info.screenHarness == "pi"
		needNativeHash := info.key == "" && p.StatusAt.IsZero() && !p.OutputAt.IsZero()
		if mx != nil && (needScreen || needNativeHash) {
			parser := "native"
			if needScreen {
				parser = info.screenHarness
				if p.Agent == "ssh" {
					parser = "ssh"
				}
			}
			screenTasks = append(screenTasks, reconcileScreenTask{
				paneIndex: paneIndex,
				pane:      p,
				cacheKey:  nativeID(inv.Scope, p, info.name) + ":" + p.SessionID,
				parser:    parser,
				changed:   info.changed,
			})
		}
	}

	samples := sampleReconcileScreens(mx, screenTasks)
	evictCodexOpenElsewhere(inv, samples, indexed, rows, loc, claimed, claimedPaneID)
	md := meta.LoadForIDs(paneMetaIDs)

	seenNativePaneID := map[string]bool{}
	screenByPaneID := map[string]mux.Pane{}
	for paneIndex, p := range inv.Panes {
		if p.Managed || p.CodexOpenElsewhere {
			continue
		}
		info, ok := classifyPaneForReconcile(p, names, harnesses, claimed, indexed, rows)
		if !ok {
			continue
		}
		if info.key == "" && p.ID != "" && (claimedPaneID[p.ID] != "" || seenNativePaneID[p.ID]) {
			continue
		}
		key := info.key
		sample, sampled := samples[paneIndex]
		if sampled {
			applyPaneScreenSample(&p, &key, info, harnesses, sample, indexed, rows, loc, claimed, inv)
			inv.Panes[paneIndex] = p
			if p.ID != "" && p.ScreenObserved {
				screenByPaneID[p.ID] = p
			}
		}
		if !p.ScreenAt.IsZero() && p.ScreenAt.Before(info.changed) {
			p.ScreenModel, p.ScreenContext, p.ScreenInput, p.ScreenWorkingAt = "", "", false, time.Time{}
		}
		if key == "" {
			key = nativeID(inv.Scope, p, info.name)
			row := buildUnlinkedNativeRow(key, p, info, sample, sampled, names, md)
			rows = append(rows, row)
			loc[key] = p.Locator
			if p.ID != "" {
				seenNativePaneID[p.ID] = true
			}
		} else {
			s := &rows[indexed[key]]
			if (s.Harness == info.screenHarness || (info.screenHarness == "codex" && (s.Format == "codex" || mux.IsCodexHarnessName(s.Harness, harnesses)))) && p.ScreenModel != "" {
				if s.Model != p.ScreenModel {
					s.CtxTok, s.CtxWindow = 0, 0
				}
				s.Model = p.ScreenModel
			}
		}
		inv.LiveSessions[key] = p
	}
	propagateScreenObservations(inv, screenByPaneID)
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

// SameNativeObservation rejects a replaced process or conversation even
// when the native handle is unchanged. It cannot establish a route.
func SameNativeObservation(row session.Session, p mux.Pane) bool {
	return row.ArchiveOwner == paneArchiveOwner(p)
}

func paneSyntheticID(prefix, scope string, p mux.Pane, label string) string {
	digest := sha256.Sum256([]byte(fmt.Sprintf("%s\x00%s\x00%s\x00%s\x00%d", scope, p.Location.Instance, p.Target(), label, p.PID)))
	return fmt.Sprintf("%s%x", prefix, digest[:12])
}

func isSyntheticID(key, prefix string) bool {
	value, ok := strings.CutPrefix(key, prefix)
	if !ok || len(value) != 24 {
		return false
	}
	_, err := hex.DecodeString(value)
	return err == nil
}

func nativeID(scope string, p mux.Pane, name string) string {
	return paneSyntheticID("pane-", scope, p, name)
}

func IsNativeID(key string) bool { return isSyntheticID(key, "pane-") }

func NativePane(inv *mux.Inventory, key string, names map[string]bool) (mux.Pane, error) {
	if inv != nil {
		harnesses := inv.Harnesses()
		for _, p := range inv.Panes {
			if p.Managed || p.Dead || p.CodexOpenElsewhere || p.Location.WindowID == "" {
				continue
			}
			name := p.HarnessForConfig(names, harnesses)
			if name == "" && mux.IsCodexPaneForConfig(p, names, harnesses) {
				name = "codex"
			}
			if name != "" && nativeID(inv.Scope, p, name) == key {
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

func resolvePaneFromInventory(mx mux.Multiplexer, inventory *mux.Inventory, noMuxMsg string, lookup func(*mux.Inventory) (mux.Pane, error)) (mux.Pane, *mux.Inventory, error) {
	if inventory == nil {
		inspector, ok := mx.(mux.Inspector)
		if !ok || !mx.Active() {
			return mux.Pane{}, nil, fmt.Errorf("%s", noMuxMsg)
		}
		inv, err := inspector.Inventory()
		if err != nil {
			return mux.Pane{}, nil, err
		}
		inventory = &inv
	}
	p, err := lookup(inventory)
	return p, inventory, err
}

func resolveNativePane(mx mux.Multiplexer, inventory *mux.Inventory, key string, names map[string]bool) (mux.Pane, *mux.Inventory, error) {
	return resolvePaneFromInventory(mx, inventory, "Session requires its original Location", func(inv *mux.Inventory) (mux.Pane, error) {
		return NativePane(inv, key, names)
	})
}

func CodexScreenThreadID(mx mux.Multiplexer, p mux.Pane, names map[string]bool, harnesses []config.Harness) (string, error) {
	if !mux.IsCodexPaneForConfig(p, names, harnesses) {
		return "", nil
	}
	if p.CodexOpenElsewhere {
		return "", mux.ErrSessionInUse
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
	return sample.threadID, nil
}

func VerifyCodexScreenText(text, _ string, wantID string) bool {
	if text == "" || wantID == "" {
		return false
	}
	sample := codexScreen(text)
	if sample.lockedElsewhere {
		return false
	}
	return sample.threadID == wantID
}

func VerifyPaneSession(mx mux.Multiplexer, p mux.Pane, expectedID string, names map[string]bool, harnesses []config.Harness) error {
	if p.Managed {
		return fmt.Errorf("managed Session %q requires its supervisor, not viewer input", expectedID)
	}
	if p.Dead {
		return fmt.Errorf("session %q: pane is dead", expectedID)
	}
	if p.CodexOpenElsewhere {
		return fmt.Errorf("session %q: %w", expectedID, mux.ErrSessionInUse)
	}
	if expectedID == "" {
		return nil
	}
	if p.Shell() {
		return fmt.Errorf("session %q: pane foreground is a shell (%s), not the harness", expectedID, p.Cmd)
	}
	if p.Cmd != "" && !mux.PaneCmdMayOwnTag(p, names, harnesses) {
		return fmt.Errorf("session %q: pane is running %q, not the expected harness", expectedID, p.Cmd)
	}
	if mux.IsCodexPaneForConfig(p, names, harnesses) {
		if _, ok := mx.(mux.ScreenReader); ok {
			resolvedID, err := CodexScreenThreadID(mx, p, names, harnesses)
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
		if mux.IsOpenCodePane(p, names, harnesses) {
			return fmt.Errorf("session %q: opencode pane is no longer on that session", expectedID)
		}
		return fmt.Errorf("session %q: pane has no verified session identity", expectedID)
	}
	if p.SessionID != expectedID {
		return fmt.Errorf("session %q: pane switched to %q before input delivery", expectedID, p.SessionID)
	}
	return nil
}

func CloseSessionPane(mx mux.Multiplexer, orig mux.Pane, id string, names map[string]bool, harnesses []config.Harness) error {
	if IsNativeID(id) {
		origCodexID := orig.ScreenThreadID
		if !orig.ScreenObserved && mux.IsCodexPaneForConfig(orig, names, harnesses) {
			if orig.SessionVerified && orig.SessionID != "" {
				origCodexID = orig.SessionID
			} else if _, canRead := mx.(mux.ScreenReader); canRead {
				var err error
				origCodexID, err = CodexScreenThreadID(mx, orig, names, harnesses)
				if err != nil {
					return fmt.Errorf("cannot verify native codex screen before close: %w", err)
				}
			}
		}
		return mux.CloseChecked(mx, orig.ID, "", func(p mux.Pane) error {
			if p.Managed != orig.Managed {
				return fmt.Errorf("Session changed before close")
			}
			return VerifyNativePane(mx, orig, origCodexID, p, names, harnesses)
		})
	}
	return mux.CloseChecked(mx, orig.ID, id, func(p mux.Pane) error {
		if p.Dead || p.ID != orig.ID || p.Location.Key() != orig.Location.Key() || p.PID != orig.PID || p.Cmd != orig.Cmd || p.Tag != orig.Tag {
			return fmt.Errorf("Session changed before close")
		}
		return VerifyPaneSession(mx, p, id, names, harnesses)
	})
}

func VerifyNativePane(mx mux.Multiplexer, orig mux.Pane, origCodexScreenID string, cur mux.Pane, names map[string]bool, harnesses []config.Harness) error {
	if cur.Dead {
		return fmt.Errorf("native pane is dead before input delivery")
	}
	if cur.CodexOpenElsewhere {
		return fmt.Errorf("native codex pane is open elsewhere before input delivery: %w", mux.ErrSessionInUse)
	}
	if cur.Shell() {
		return fmt.Errorf("pane foreground is a shell (%s), not the expected harness", cur.Cmd)
	}
	if cur.Cmd != "" && !mux.PaneCmdMayOwnTag(cur, names, harnesses) {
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
	if sessionChanged && !(mux.IsCodexPaneForConfig(cur, names, harnesses) && !orig.SessionVerified && !cur.SessionVerified && orig.SessionID == "" && orig.Tag != "" && cur.SessionID == orig.Tag) {
		return fmt.Errorf("native pane switched to another session before input delivery")
	}
	if origHarness := orig.HarnessForConfig(names, harnesses); origHarness != "" && cur.HarnessForConfig(names, harnesses) != origHarness {
		return fmt.Errorf("native pane switched harness from %q to %q before input delivery", origHarness, cur.HarnessForConfig(names, harnesses))
	}
	if cur.Cmd != orig.Cmd || (orig.PID > 0 && cur.PID != orig.PID) {
		return fmt.Errorf("native pane process changed before input delivery")
	}
	if mux.IsCodexPaneForConfig(cur, names, harnesses) {
		if _, ok := mx.(mux.ScreenReader); ok {
			curScreenID, err := CodexScreenThreadID(mx, cur, names, harnesses)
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
