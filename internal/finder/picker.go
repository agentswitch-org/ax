package finder

import (
	"cmp"
	"container/list"
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/agentswitch-org/ax/internal/broker"
	"github.com/agentswitch-org/ax/internal/fuzzy"
	"github.com/agentswitch-org/ax/internal/keys"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/pickerview"
	"github.com/agentswitch-org/ax/internal/retention"
	"github.com/agentswitch-org/ax/internal/search"
	"github.com/agentswitch-org/ax/internal/service"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/state"
	"github.com/agentswitch-org/ax/internal/uistate"
	"github.com/agentswitch-org/ax/internal/update"
	"github.com/agentswitch-org/ax/internal/view"
	"github.com/charmbracelet/x/ansi"
)

const (
	mNormal = iota
	mFilter
	mContent
)

type scopeMode int

const (
	scopeMain scopeMode = iota
	scopeAll
	scopeLive
	scopeNeedsYou
	scopeWorking
	scopeIdle
	scopeLiveAll
	scopeSubagents
)

const (
	tick                 = 80 * time.Millisecond
	idleTick             = 400 * time.Millisecond
	reindexInterval      = 900 * time.Millisecond
	livePreviewWorkEvery = 800 * time.Millisecond
	livePreviewIdleEvery = 2500 * time.Millisecond
	holdRepeatInterval   = 45 * time.Millisecond
	holdRepeatMaxDur     = 10 * time.Second
)

type archiveEdit struct {
	archived   bool
	archivedAt time.Time
	owner      string
}

type dismissedSession struct {
	key, owner, run string
	filter          retention.ArchiveFilter
}

func sessionKey(s *session.Session) string {
	if s.Host == "" {
		return s.ID
	}
	return s.Host + "/" + s.ID
}

func (p *picker) dismissal(s *session.Session) dismissedSession {
	return dismissedSession{sessionKey(s), s.ArchiveOwner, s.ManagedRunID, p.archive}
}

type archiveBatchResult struct {
	archived   int
	unarchived int
	failed     int
	firstErr   error
}

type columnTextKey struct {
	session string
	column  int
}

type picker struct {
	locations   locationSidebar
	clientIndex *broker.ClientHistoryIndex
	hostMux     string
	View
	layout                                    string
	stackedPreviewPercent, sidePreviewPercent int
	listLeft, previewLeft                     int
	previewFocused                            bool
	gesture                                   mouseGesture
	lastClickKey                              string
	lastClickTime                             time.Time
	lastLivePreviewKey                        string
	lastLivePreviewAt                         time.Time

	mx mux.Multiplexer
	sc *screen

	hostFilter  string
	groupFilter string
	groupBy     string
	collapsed   map[string]bool
	groupRows   []groupRow
	km          keys.Map

	confirmFn           func(string) bool
	loading             bool
	loadingSince        time.Time
	awaitingBind        bool
	prevOpen            time.Time
	openStamp           int64
	unread              map[string]time.Time
	screenWait          map[string]time.Time
	notice              string
	rejection           string
	flashText           string
	flashUntil          time.Time
	modeChanges         map[string]modeChange
	archiveEdits        map[string]archiveEdit
	dismissed           map[dismissedSession]bool
	renames             map[string]remoteRename
	renameReady         chan renameResult
	mode                int
	query               string
	batchInput          bool
	filterDirty         bool
	committed           int
	filterCol           int
	filterKey           string
	visual              int
	visualKey           string
	matches             []int
	baseBuf             []int
	matchBuf            []int
	cursor              int
	top                 int
	marks               map[string]bool
	selCol              int
	sortCol             int
	sortDesc            bool
	sortTouched         bool
	savedSortCol        string
	savedSortDesc       *bool
	prefsMod            time.Time
	expandedCols        map[string]bool
	scope               scopeMode
	archive             retention.ArchiveFilter
	hideNonAgentPanes   bool
	colPrefs            []colPref
	frame               int
	preview             []string
	previewTop          int
	previewKey          string
	previewStick        bool
	previewDirty        bool
	previewReset        bool
	previewCache        map[previewID]previewResult
	previewLRU          *list.List
	previewElems        map[previewID]*list.Element
	previewCacheBytes   int
	shownPreview        previewID
	fetching            map[previewID]bool
	previewReady        chan previewResult
	matchLines          []int
	matchIdx            int
	searches            [2]contentSearch
	searchReady         chan searchResult
	searcher            search.Searcher
	contentInFlight     bool
	done                chan struct{}
	rowText             map[columnTextKey]string
	selfID              string
	lastSession         string
	lastTargets         map[string]string
	reindexReady        chan HostUpdate
	reindexInFlight     bool
	restoreChecked      bool
	lastReindex         time.Time
	axql                axqlWorkspace
	axqlExecReady       chan axqlExecMsg
	inNonEditorPaste    bool
	axqlFilter          axqlFilterState
	queryHostKeys       map[string]bool
	queryLocationPrev   *queryLocationView
	queryHostPrev       *pickerViewSnapshot
	axqlLastQuery       string
	axqlLastCursor      int
	axqlLastCursorText  string
	axqlHasCursor       bool
	axqlLastSaved       string
	axqlDraftLoaded     bool
	axqlDraftDirty      bool
	axqlDraftBaseRev    uint64
	axqlDraftEditedAt   int64
	axqlPageSize        int
	axqlQueryTimeout    time.Duration
	axqlBatchTimeout    time.Duration
	axqlBusyDelay       time.Duration
	axqlRefreshReady    chan axqlRefreshResult
	axqlRefreshGen      uint64
	axqlRefreshInFlight bool
	axqlRefreshDirty    bool
	axqlLastRefresh     time.Time
	axqlRefreshInterval time.Duration
	axqlCatalogFP       uint64
	loadedRawPrefs      uiPrefs
	presets             presetState
	choice              Choice
	summary             view.Metrics
	hiddenSubagents     int
	working             bool
	attention           int
	keyHold
}

// SelectionError keeps a rejected selection in the picker for correction.
type SelectionError string

func (e SelectionError) Error() string { return string(e) }

func (p *picker) run(act func(Choice) error) error {
	sc, err := openPickerScreen()
	if err != nil {
		return err
	}
	p.sc = sc
	defer sc.close()
	p.marks = map[string]bool{}
	p.visual = -1
	p.searcher = search.New(p.Config)
	p.selfID = os.Getenv("AX_SESSION_ID")
	prefs := loadPrefs()
	p.loadedRawPrefs = prefs
	p.prefsMod = prefsModTime()
	p.applyLoadedPrefs(prefs)
	p.lastSession, p.lastTargets = prefs.LastSession, prefs.LastTargets
	p.unread, p.screenWait = prefs.Unread, prefs.ScreenWait
	if prefs.LastOpen > 0 {
		p.prevOpen = time.Unix(prefs.LastOpen, 0)
	}
	p.openStamp = time.Now().Unix()
	p.scope, p.archive = scopeMain, retention.ActiveOnly
	var loadReady chan View
	if p.Load != nil {
		p.km = keys.Build(p.Config.Keys)
		p.loading = true
		p.loadingSince = time.Now()
		loadReady = make(chan View, 1)
		load := p.Load
		go func() { loadReady <- load() }()
	} else {
		p.applyInitialLoad(p.View, false)
	}
	return p.runEventLoop(loadReady, act)
}

func (p *picker) runEventLoop(loadReady chan View, act func(Choice) error) error {
	sc := p.sc
	defer p.stopHold()
	defer func() {
		if t := p.axql.terminal; t != nil {
			t.close()
		}
		p.stopNvim()
		p.syncAXQLDraft()
		p.persistAXQLDraft()
		p.axql.stopBusyTimer()
		p.axql.clearQueue()
		if p.axql.inFlightCancel != nil {
			p.axql.inFlightCancel()
		}
		if sc != nil && sc.editorKeys {
			sc.setAXQLEditorModes(false)
		}
	}()
	if p.done == nil {
		p.done = make(chan struct{})
		defer func() {
			close(p.done)
			p.done = nil
		}()
	}
	if p.marks == nil {
		p.marks = map[string]bool{}
	}
	if p.previewReady == nil {
		p.previewReady = make(chan previewResult, 4)
	}
	if p.searchReady == nil {
		p.searchReady = make(chan searchResult, 4)
	}
	for i := range p.searches {
		if p.searches[i].timer == nil {
			p.searches[i].timer = time.NewTimer(time.Hour)
			p.searches[i].timer.Stop()
			defer p.searches[i].timer.Stop()
		}
	}
	if p.reindexReady == nil {
		p.reindexReady = make(chan HostUpdate, 1)
	}
	if p.axqlRefreshReady == nil {
		p.axqlRefreshReady = make(chan axqlRefreshResult, 2)
	}
	if p.axqlExecReady == nil {
		p.axqlExecReady = make(chan axqlExecMsg, 2)
		defer func() { p.axqlExecReady = nil }()
	}

	currentTick := tick
	t := time.NewTicker(currentTick)
	defer t.Stop()

	pv := time.NewTimer(time.Hour)
	pv.Stop()
	defer pv.Stop()
	previewArmed := false
	nextReindex := time.Now().Add(reindexInterval)
	nextPreviewRefresh := time.Now().Add(livePreviewWorkEvery)
	redraw := true
	finishChoice := func() (bool, error) {
		p.stopHold()
		if sc != nil && sc.editorKeys {
			sc.setAXQLEditorModes(false)
		}
		// A foreground Session handoff may replace this process. Finish the
		// worksheet before act, not just in the event loop's deferred cleanup.
		hadNvim := p.axql.nvim != nil
		p.stopNvim()
		choice := p.finish()
		if !choice.New && !choice.NewArgs && len(choice.Picked) == 0 {
			return true, nil
		}
		// Release the terminal for a dialog or an exec handoff, but keep
		// the picker, its live updates, filters and selection until commit.
		sc.close()
		err := act(choice)
		var launchError string
		if rejected, ok := err.(SelectionError); ok {
			if choice.New || choice.NewArgs {
				launchError = rejected.Error()
			} else {
				p.reportError("", rejected)
			}
		} else if choice.Permissions != "" && len(choice.Picked) == 1 {
			if err != nil {
				p.reportError("Permissions: ", err)
			} else {
				p.notice = ""
				p.rememberMode(choice.Picked[0], choice.Permissions == "on", false)
			}
		} else if !errors.Is(err, context.Canceled) {
			return true, err
		}
		p.choice = Choice{}
		if err := sc.resume(); err != nil {
			return true, err
		}
		if hadNvim {
			p.startNativeWorksheet()
		}
		p.syncAXQLEditorModes()
		if launchError != "" {
			return p.showActionError("New session", launchError, true), nil
		}
		return false, nil
	}
	handleEvent := func(e ev, ok bool) (bool, error) {
		if !ok || e.t == evEOF {
			p.stopHold()
			return true, nil
		}
		if p.handleInputBatch(e) {
			return finishChoice()
		}
		return false, nil
	}
	eventsClosed := false
	handleBusyEvent := func(e ev, ok bool) (bool, error) {
		if !ok || e.t == evEOF {
			eventsClosed = true
			p.cancelAXQLInFlight()
			p.axql.pendingEvs = append(p.axql.pendingEvs[:0], ev{t: evEOF})
			return false, nil
		}
		if p.sc.acceptResize(e) {
			return false, nil
		}
		if p.axql.inFlightOp == axqlOpYank {
			if p.consumeAXQLResultPaste(e) {
				return false, nil
			}
			switch e.t {
			case evEnter:
				// Enter belongs to Visual mode. Never replay it after a copy
				// clears the range, when it could open the underlying Session.
				if !p.axql.inFlightCanceling {
					p.cancelAXQLInFlight()
				}
				return false, nil
			case evRune, evUp, evDown, evLeft, evRight, evHome, evEnd, evPgUp, evPgDn, evCtrl, evTab, evShiftEnter:
				// A motion must cancel, not copy an obsolete selection first.
				if !p.axql.inFlightCanceling {
					p.cancelAXQLInFlight()
					p.axql.pendingEvs = append(p.axql.pendingEvs, e)
				}
				return false, nil
			}
		}
		if p.axql.inFlightCanceling {
			if e.t == evCtrlC {
				p.axql.pendingEvs = append(p.axql.pendingEvs[:0], ev{t: evCtrlC})
			}
			return false, nil
		}
		switch e.t {
		case evEsc:
			p.cancelAXQLInFlight()
		case evCtrlC:
			p.cancelAXQLInFlight()
			p.axql.pendingEvs = append(p.axql.pendingEvs[:0], ev{t: evCtrlC})
		case evMouse:
			if e.m.action == mouseUp && e.m.button == 0 {
				if hEv, hit := p.hintAt(e.m.x, e.m.y); hit && hEv.t == evEsc {
					p.cancelAXQLInFlight()
				}
			}
		case evHold:
		default:
			p.axql.pendingEvs = append(p.axql.pendingEvs, e)
		}
		return false, nil
	}
	defaultViewStarted := false
	maybeStartDefaultView := func() {
		if defaultViewStarted || p.loading {
			return
		}
		defaultViewStarted = true
		p.startDefaultPickerView()
	}
	maybeStartDefaultView()
	for {
		if redraw && !p.axql.ed.inPaste && !p.inNonEditorPaste && !(p.axql.inFlight && !p.axql.busyShown) {
			p.sc.setMouse(p.mouseEnabled())
			p.sc.render(p.frameLines())
		}
		hasVisibleSpinner := p.loading || p.isPreviewLoading() || (!p.axqlResultsActive() && (p.working || p.hasPendingYolo()))
		wantTick := idleTick
		if hasVisibleSpinner || p.flashText != "" {
			wantTick = tick
		}
		if wantTick != currentTick {
			currentTick = wantTick
			t.Reset(currentTick)
		}
		redraw = true
		if !p.axql.inFlight && len(p.axql.pendingEvs) > 0 {
			next := p.axql.pendingEvs[0]
			p.axql.pendingEvs = p.axql.pendingEvs[1:]
			if next.t == evEOF {
				p.stopHold()
				return nil
			}
			if next.t != evHold {
				p.stopHold()
				if p.handle(next) {
					if done, err := finishChoice(); done {
						return err
					}
				}
			}
			continue
		}
		var eventsCh <-chan ev
		if !eventsClosed && (!p.axql.inFlight || p.axql.busyShown) {
			eventsCh = sc.events
		}
		var holdCh <-chan time.Time
		if !p.axql.inFlight {
			holdCh = p.holdTimerCh()
		}
		select {
		case e, ok := <-eventsCh:
			if p.axql.inFlight && p.axql.busyShown {
				if done, err := handleBusyEvent(e, ok); done {
					return err
				}
				continue
			}
			if done, err := handleEvent(e, ok); done {
				return err
			}
		case <-p.axql.nvimWake():
			p.handleNvimUpdate()
		case data := <-p.axql.terminalOutput():
			p.axql.terminal.vt.Write(data)
		case <-p.axql.terminalDone():
			p.finishWorksheetTerminal()
		case <-p.axql.terminalOverflow():
			p.axql.notice = "Editor busy; input dropped · review changes"
		case <-p.axql.busyTimerCh():
			p.axql.busyShown = true
		case msg := <-p.axqlExecReady:
			p.handleAXQLExecMsg(msg)
		case <-holdCh:
			// Prioritize queued real input or hold-off over a concurrent tick.
			select {
			case next, ok := <-sc.events:
				if done, err := handleEvent(next, ok); done {
					return err
				}
			default:
				redraw = p.handleHoldTick(time.Now())
			}
		case lv := <-loadReady:
			loadReady = nil
			if lv.Err != nil {
				return lv.Err
			}
			if len(lv.Sessions) == 0 && lv.HostUpdates == nil && lv.Inventory == nil {
				return ErrNoSessions
			}
			p.applyInitialLoad(lv, true)
			if len(p.Sessions) == 0 && lv.Inventory == nil {
				p.loading = true
			}
			maybeStartDefaultView()
		case hu, ok := <-p.HostUpdates:
			if !ok {
				p.HostUpdates = nil
				if p.loading {
					return ErrNoSessions
				}
				continue
			}
			p.applyHostUpdate(hu)
			maybeStartDefaultView()
		case <-pv.C:
			previewArmed = false
			p.buildPreview()
		case pr := <-p.previewReady:
			p.applyPreview(pr)
		case r := <-p.renameReady:
			p.finishRemoteRename(r)
		case <-p.searches[remoteSearch].timer.C:
			p.kickSearch(remoteSearch)
		case <-p.searches[localSearch].timer.C:
			p.kickSearch(localSearch)
		case rr := <-p.reindexReady:
			p.reindexInFlight = false
			p.applyReindex(rr)
		case ar := <-p.axqlRefreshReady:
			p.applyAXQLRefresh(ar)
		case sr := <-p.searchReady:
			p.applySearchResult(sr)
		case <-t.C:
			now := time.Now()
			if !now.Before(nextReindex) {
				interval := reindexInterval
				if p.hasPendingYolo() {
					interval = 400 * time.Millisecond
				}
				nextReindex = now.Add(interval)
				p.kickReindex()
			}
			if !now.Before(nextPreviewRefresh) {
				nextPreviewRefresh = now.Add(livePreviewWorkEvery)
				p.kickLivePreviewRefresh()
			}
			p.tickAXQLRefresh(now)
			clockChanged := p.tickPresetClock(now)
			redraw = hasVisibleSpinner || clockChanged
			if p.flashText != "" && !now.Before(p.flashUntil) {
				p.flashText = ""
				redraw = true
			}
			if redraw {
				p.frame++
			}
		}
		if p.previewDirty && (!previewArmed || p.previewReset) {
			pv.Reset(60 * time.Millisecond)
			previewArmed = true
			p.previewReset = false
		}
	}
}

func (p *picker) applySort() {
	view.Sort(p.Config, p.Sessions, p.Models, p.sortCol, p.sortDesc, p.Meta)
}

func (p *picker) groupNames() []string {
	seen := map[string]bool{}
	var out []string
	for _, s := range p.Sessions {
		appendUniqueStr(&out, seen, s.Group)
	}
	return out
}

type groupRow struct {
	key          string
	label        string
	live         int
	panes        int
	working      int
	waiting      int
	doneResident int
	idle         int
	concluded    int
	cost         float64
	latest       time.Time
	collapsed    bool
	members      []int
}

func columnGroupDim(colKey string) string {
	key := view.ColKey(colKey)
	switch key {
	case "host", "dir", "harness", "model", "run", "state",
		"status", "lifecycle", "activity", "effort", "yolo", "archived":
		return key
	case "win":
		return "location"
	}
	if tag, ok := strings.CutPrefix(key, "tag:"); ok && tag != "" {
		return "tag:" + tag
	}
	return ""
}

func isGroupableDim(dim string) bool {
	switch dim {
	case "host", "dir", "harness", "location", "mux", "model", "run", "state",
		"status", "lifecycle", "activity", "effort", "yolo", "archived":
		return true
	}
	tag, ok := strings.CutPrefix(dim, "tag:")
	return ok && tag != ""
}

func (p *picker) groupByDims() []string {
	dims := []string{"", "host", "dir", "harness", "location", "model", "run", "state"}
	seen := make(map[string]bool, len(dims)+8)
	for _, d := range dims {
		seen[d] = true
	}
	if len(p.locations.browsableMuxes()) > 1 {
		appendUniqueStr(&dims, seen, "mux")
	}
	for i := range view.NumCols(p.Config) {
		appendUniqueStr(&dims, seen, columnGroupDim(view.ColumnKey(p.Config, i)))
	}
	for _, k := range session.LabelKeys(p.Sessions) {
		appendUniqueStr(&dims, seen, "tag:"+k)
	}
	if cur := uistate.CanonicalGroupBy(p.groupBy); cur != "" && isGroupableDim(cur) {
		appendUniqueStr(&dims, seen, cur)
	}
	return p.presetGroupByDims(dims)
}

func (p *picker) chooseGroupBy() {
	dims := p.groupByDims()
	labels := make([]string, len(dims))
	for i, dim := range dims {
		labels[i] = p.presetGroupLabel(dim)
	}
	if p.cycleView("Group", labels, p.presetGroupLabel(p.groupBy), p.cycleMenu(keys.GroupBy), func(p *picker, i int) {
		if uistate.CanonicalGroupBy(p.groupBy) != dims[i] {
			p.groupBy = dims[i]
			p.collapsed = map[string]bool{}
		}
	}) {
		p.saveCurrentPrefs()
	}
}

func (p *picker) applyLoadedPrefs(prefs uiPrefs) {
	p.locations.width = prefs.LocationsWidth
	p.locations.hidden = prefs.HideLocations
	p.locations.hideClosed = prefs.HideClosedLocations
	p.hideNonAgentPanes = prefs.HideNonAgentPanes
	p.locations.desc = prefs.LocationsDescending
	p.locations.groupBy = prefs.locationsGroupBy()
	if len(prefs.CollapsedLocations) > 0 {
		p.locations.collapsed = make(map[string]bool, len(prefs.CollapsedLocations))
		for _, pk := range prefs.CollapsedLocations {
			p.locations.collapsed[pk] = true
		}
	} else {
		p.locations.collapsed = nil
	}
	if prefs.Layout == "stacked" || prefs.Layout == "side-by-side" {
		p.layout = prefs.Layout
	}
	p.groupBy = prefs.groupBy()
	p.collapsed = prefs.collapsedFor(p.groupBy)
	p.stackedPreviewPercent, p.sidePreviewPercent = prefs.StackedPreviewPercent, prefs.SidePreviewPercent
	p.colPrefs = prefs.Columns
	p.savedSortCol = prefs.SortCol
	p.savedSortDesc = prefs.SortDesc
}

func (p *picker) saveCurrentPrefs() bool {
	var (
		sortCol  string
		sortDesc *bool
	)
	if p.sortTouched || p.savedSortCol != "" {
		if k := view.ColumnKey(p.Config, p.sortCol); k != "" {
			sortCol = k
			d := p.sortDesc
			sortDesc = &d
		}
	}
	hidden, hideClosed, collapsed := p.locations.hidden, p.locations.hideClosed, p.locations.collapsed
	if prev := p.queryLocationPrev; prev != nil {
		hidden, hideClosed, collapsed = prev.hidden, prev.hideClosed, prev.collapsed
	}
	if err := savePrefs(uiPrefs{
		HideLocations: hidden, HideClosedLocations: hideClosed, HideNonAgentPanes: p.hideNonAgentPanes,
		LocationsWidth: p.locations.width, LocationsDescending: p.locations.desc,
		LocationsGroupBy:      cmp.Or(p.locations.groupBy, "none"),
		StackedPreviewPercent: p.stackedPreviewPercent, SidePreviewPercent: p.sidePreviewPercent,
		Layout:  p.layout,
		GroupBy: cmp.Or(uistate.CanonicalGroupBy(p.groupBy), "none"), Collapsed: groupKeys(p.collapsed, true), Expanded: groupKeys(p.collapsed, false),
		SortCol: sortCol, SortDesc: sortDesc,
		CollapsedLocations: groupKeys(collapsed, true),
		Columns:            p.colPrefs, LastOpen: p.openStamp, LastSession: p.lastSession, LastTargets: p.lastTargets,
		Unread: p.unread, ScreenWait: p.screenWait,
	}); err != nil {
		p.notice = "Cannot save view: " + err.Error()
		return false
	}
	p.prefsMod = prefsModTime()
	return true
}

func groupKeys(m map[string]bool, folded bool) []string {
	var keys []string
	for k, v := range m {
		if v == folded {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	return keys
}

var nonAgentPivotKeys = map[string]string{
	"harness":   "\xffnonagent",
	"model":     "\xffnonagent",
	"run":       "\xffnonagent",
	"effort":    "\xffnonagent",
	"state":     "5:pane",
	"status":    "11:pane",
	"lifecycle": "pane",
	"activity":  "4:pane",
	"yolo":      "2:pane",
	"archived":  "2:pane",
}

func (p *picker) pivotKey(s session.Session) (string, string) {
	key := session.Key(s)
	m := p.Meta[key]
	groupBy := uistate.CanonicalGroupBy(p.groupBy)
	if ck, cl, ok := p.customPivotKey(s); ok {
		return ck, cl
	}
	if s.NonAgent || m.NonAgent {
		if k, ok := nonAgentPivotKeys[groupBy]; ok {
			return k, "Non-agent panes"
		}
		if strings.HasPrefix(groupBy, "tag:") {
			return "\xffnonagent", "Non-agent panes"
		}
	}
	switch {
	case groupBy == "host":
		return cmp.Or(s.Host, "\x00local"), view.HostLabel(s.Host)
	case groupBy == "dir":
		return cmp.Or(s.Dir, "\x00nodir"), view.TildePath(s.Dir)
	case groupBy == "harness":
		return cmp.Or(s.Harness, "\x00unknown"), cmp.Or(s.Harness, "(unknown)")
	case groupBy == "location":
		if m.LocationKey != "" {
			return m.LocationKey, cmp.Or(m.LocationPath, m.Locator)
		}
		if loc := p.locations.remoteLive[key]; loc.IsTarget() {
			return loc.Key(), cmp.Or(loc.DisplayPath(), m.Locator)
		}
		if m.Locator == "" {
			return "\x00noloc", "(no location)"
		}
		return m.Locator, m.Locator
	case groupBy == "mux":
		muxName := cmp.Or(m.Mux, s.Mux)
		return cmp.Or(muxName, "\x00nomux"), cmp.Or(muxName, "(no Client)")
	case groupBy == "model":
		return cmp.Or(s.Model, "\x00nomodel"), cmp.Or(s.Model, "(unknown model)")
	case groupBy == "run":
		if s.Group == "" {
			return "\x00solo:" + key, "(no run)"
		}
		return s.Group, s.Group
	case groupBy == "state":
		switch {
		case needsAttention(m.Waiting):
			return "0:needs", "Needs you"
		case isWorking(m):
			return "1:working", "Working"
		case m.State == state.Live:
			return "2:live", "Live"
		case m.State == state.Crash:
			return "3:crash", "Crash"
		default:
			return "4:stopped", "Stopped"
		}
	case groupBy == "status":
		switch m.Waiting {
		case "input":
			return "0:needs_you", "Needs you"
		case "auth":
			return "1:needs_auth", "Needs auth"
		case "done":
			return "2:review", "Review"
		case "children":
			return "3:waiting", "Waiting"
		}
		switch {
		case m.Failed:
			return "4:failed", "Failed"
		case m.Done:
			return "5:done", "Done"
		case m.Activity == state.Working:
			return "6:working", "Working"
		case m.Detached && m.State == state.Live:
			return "7:detached", "Detached"
		case m.State == state.Live:
			return "8:idle", "Idle"
		case m.State == state.Crash:
			return "9:crash", "Crash"
		default:
			return "10:inactive", "Inactive"
		}
	case groupBy == "lifecycle":
		life := cmp.Or(m.DisplayPhase, m.Lifecycle)
		if life == "" {
			return "\x00unknown", "(unknown)"
		}
		return life, cmp.Or(view.LifecycleLabel(life), life)
	case groupBy == "activity":
		switch {
		case m.Waiting != "":
			return "0:waiting", "Waiting"
		case m.Activity == state.Working:
			return "1:working", "Working"
		case m.Activity == state.Idle || m.State == state.Live:
			return "2:idle", "Idle"
		default:
			return "3:inactive", "Inactive"
		}
	case groupBy == "effort":
		e := strings.TrimSpace(s.Effort)
		return cmp.Or(e, "\x00unset"), cmp.Or(e, "(unset)")
	case groupBy == "yolo":
		if m.Yolo || m.YoloPending != "" {
			return "0:yolo", "YOLO"
		}
		return "1:standard", "Standard"
	case groupBy == "archived":
		if m.Archived || s.Archived {
			return "1:archived", "Archived"
		}
		return "0:active", "Active"
	case strings.HasPrefix(groupBy, "tag:"):
		tk := strings.TrimPrefix(groupBy, "tag:")
		if v := session.LabelValue(s.Labels, tk); v != "" {
			return v, tk + "=" + v
		}
		return "\x00untagged", "(untagged)"
	}
	return "", ""
}

func (p *picker) groupMatches() {
	p.groupRows = nil
	showCost := view.ColumnIndex(p.Config, "cost") >= 0
	byUpdated := p.sortCol < 0 || view.ColumnKey(p.Config, p.sortCol) == "age"
	buckets := map[string]int{}
	for _, i := range p.matches {
		s := p.Sessions[i]
		key, label := p.pivotKey(s)
		index, exists := buckets[key]
		if !exists {
			index = len(p.groupRows)
			buckets[key] = index
			p.groupRows = append(p.groupRows, groupRow{key: key, label: label, collapsed: p.collapsed[key]})
		}
		g := &p.groupRows[index]
		g.members = append(g.members, i)
		m := p.Meta[session.Key(s)]
		if s.NonAgent || m.NonAgent {
			g.panes++
			if byUpdated && g.panes < len(g.members) {
				continue // Shell output isn't Session activity.
			}
		} else {
			if byUpdated && g.panes == len(g.members)-1 {
				g.latest = time.Time{}
			}
			if m.State == state.Live {
				g.live++
			}
			p.addRunPhaseCounts(g, m)
			if showCost {
				if cost := view.Cost(s, p.Models); cost > 0 {
					g.cost += cost
				}
			}
		}
		if updated := view.ActivityTime(s, m); updated.After(g.latest) {
			g.latest = updated
		}
	}
	sort.SliceStable(p.groupRows, func(a, b int) bool {
		if byUpdated {
			x, y := &p.groupRows[a], &p.groupRows[b]
			if panesA, panesB := x.panes == len(x.members), y.panes == len(y.members); panesA != panesB {
				return !panesA
			}
			if !p.sortDesc {
				return x.latest.Before(y.latest)
			}
		}
		return p.groupRows[a].latest.After(p.groupRows[b].latest)
	})
	out := make([]int, 0, len(p.matches)+len(p.groupRows))
	for n, g := range p.groupRows {
		out = append(out, -n-1)
		for _, i := range g.members {
			if !g.collapsed || rowMustSurfaceCollapsed(p.Meta[session.Key(p.Sessions[i])]) {
				out = append(out, i)
			}
		}
	}
	p.matches = out
}

func rowMustSurfaceCollapsed(m view.RowMeta) bool {
	return m.Waiting == "input" || m.Waiting == "auth" || m.Waiting == "children"
}

func (p *picker) addRunPhaseCounts(g *groupRow, m view.RowMeta) {
	switch m.DisplayPhase {
	case state.DisplayLiveWorking:
		g.working++
	case state.DisplayLiveDoneResident:
		g.doneResident++
	case state.DisplayConcluded:
		g.concluded++
	case state.DisplayLiveWaiting:
		if m.Waiting != "" {
			g.waiting++
		} else {
			g.idle++
		}
	}
}

func (p *picker) headerToggle() bool {
	g, ok := p.rowHeader(p.cursor)
	if !ok {
		return false
	}
	p.collapsed[g.key] = !g.collapsed
	p.saveCurrentPrefs()
	p.recompute()
	return true
}

func (p *picker) setCollapsedAll(collapse bool) {
	if p.groupBy == "" || p.mode != mNormal {
		return
	}
	if collapse {
		for _, g := range p.groupRows {
			p.collapsed[g.key] = true
		}
		p.cursor = 0
	} else {
		p.expandGroups()
	}
	p.saveCurrentPrefs()
	p.recompute()
}

func (p *picker) promptText(label, header, initial string) string {
	text, _ := p.sc.editText(initial, func(text string) []string {
		return p.overlay(p.sc.textBox(label, header, text))
	})
	return text
}

func (sc *screen) textBox(label, header, buf string) []string {
	inner := max(view.Width(label)+view.Width(buf)+1, view.Width(header), 44)
	if m := sc.cols - 6; m > 0 {
		inner = min(inner, m)
	}
	var heading []string
	if header != "" {
		heading = []string{view.ANSI("2", view.Truncate(header, inner, "…"))}
	}
	// Keep the editable component and cursor visible even after a long space name.
	if space, ok := strings.CutSuffix(label, " / "); ok {
		label = view.Clip(space, max(1, inner-4-min(max(8, view.Width(buf)), inner/2))) + " / "
	}
	room := max(0, inner-view.Width(label)-1)
	if w := view.Width(buf); w > room {
		buf = view.CellWindow(buf, w-room, room)
	}
	return frameBox(inner, heading, []string{view.ANSI("1;36", label) + buf + "\x1b[7m \x1b[0m"})
}

func frameBox(width int, sections ...[]string) []string {
	bar := strings.Repeat("─", width+2)
	box := []string{view.ANSI("90", "╭"+bar+"╮")}
	for _, rows := range sections {
		if len(rows) == 0 {
			continue
		}
		if len(box) > 1 {
			box = append(box, view.ANSI("90", "├"+bar+"┤"))
		}
		for _, row := range rows {
			box = append(box, view.ANSI("90", "│")+" "+view.Pad(row, width)+" "+view.ANSI("90", "│"))
		}
	}
	return append(box, view.ANSI("90", "╰"+bar+"╯"))
}

func appendMatches(out, base []int, keep func(int) bool) []int {
	for _, i := range base {
		if keep(i) {
			out = append(out, i)
		}
	}
	return out
}

type rowRef struct {
	sessionKey string
	headerKey  string
}

func (r rowRef) valid() bool { return r.sessionKey != "" || r.headerKey != "" }

func (p *picker) cursorRef() rowRef { return p.refAt(p.cursor) }

func (p *picker) recompute() { p.recomputeKeeping(p.cursorRef()) }

func (p *picker) filterKind() int {
	if p.mode == mNormal {
		return p.committed
	}
	return p.mode
}

func (p *picker) filterSessions(base []int) []int {
	switch p.filterKind() {
	case mFilter:
		return p.fuzzy(base, p.query)
	case mContent:
		return p.content(base, p.query)
	}
	p.matchBuf = append(p.matchBuf[:0], base...)
	return p.matchBuf
}

func (p *picker) recomputeKeeping(ref rowRef) {
	base, hidden := p.scopedAndHidden()
	candidates := base
	revealed := -1
	if p.filterKind() == mFilter && p.filterColumn() < 0 {
		revealed = p.revealHiddenWorkerByID(base, hidden, p.query)
		if revealed >= 0 {
			candidates = insertSortedIndex(base, revealed)
		}
	}
	p.matches = p.filterSessions(candidates)
	p.hiddenSubagents = len(hidden)
	if revealed >= 0 && slices.Contains(p.matches, revealed) {
		p.hiddenSubagents--
	}
	p.summarize()
	if p.mode == mNormal && p.groupBy != "" {
		p.groupMatches()
	}

	if p.visualKey != "" {
		p.visual = p.matchIndexOf(p.visualKey)
		if p.visual < 0 {
			p.visualKey = ""
		}
	} else if p.visual >= len(p.matches) {
		p.visual = len(p.matches) - 1
	}
	if !p.restoreCursorRef(ref) {
		p.clampCursor()
	}
	p.fixScroll()
	p.working = slices.ContainsFunc(p.matches, func(i int) bool {
		if i < 0 {
			return false
		}
		s := &p.Sessions[i]
		return !s.NonAgent && p.Meta[sessionKey(s)].Activity == state.Working
	})
	p.markPreviewDirty()
}

// Delegation tags affect the picker only. Parent alone can mean a fork.
func pickerSubagent(s *session.Session) bool {
	return s.Subagent || len(s.Labels) > 0 && session.LabelValue(s.Labels, "ax.parent") != ""
}

func (p *picker) hiddenByTopLevelState(s *session.Session, m *view.RowMeta) bool {
	if s.NonAgent || m.NonAgent || !pickerSubagent(s) {
		return false
	}
	switch p.scope {
	case scopeMain:
		return true
	case scopeLive:
		return m.State == state.Live
	default:
		return false
	}
}

func (p *picker) inScope(s session.Session, m view.RowMeta) bool {
	return p.inScopePtr(&s, &m)
}

func (p *picker) inScopePtr(s *session.Session, m *view.RowMeta) bool {
	if s.NonAgent || m.NonAgent {
		if p.hideNonAgentPanes {
			return false
		}
		return p.scope == scopeMain || p.scope == scopeLive || p.scope == scopeAll || p.scope == scopeLiveAll
	}
	switch p.scope {
	case scopeMain:
		return !pickerSubagent(s)
	case scopeLive:
		return m.State == state.Live && !pickerSubagent(s)
	case scopeLiveAll:
		return m.State == state.Live
	case scopeSubagents:
		return pickerSubagent(s)
	case scopeNeedsYou:
		return m.State == state.Live && needsAttention(m.Waiting)
	case scopeWorking:
		return m.State == state.Live && isWorking(*m)
	case scopeIdle:
		return m.State == state.Live && !isWorking(*m) && !needsAttention(m.Waiting)
	}
	return true
}

func (p *picker) inArchive(s *session.Session) bool {
	if p.dismissed != nil && p.dismissed[p.dismissal(s)] {
		return false
	}
	if s.NonAgent {
		return p.archive != retention.ArchivedOnly
	}
	return p.archive == retention.All || s.Archived == (p.archive == retention.ArchivedOnly)
}

func (p *picker) inBaseView(s *session.Session, key string, m *view.RowMeta) bool {
	if s.NonAgent || m.NonAgent {
		if !p.includeNonAgentLocationRow(s, key, m) {
			return false
		}
	} else if !p.includeLocationRow(s, key, m) {
		return false // history is not a current Target for a live Session
	}
	return p.inArchive(s) &&
		(p.hostFilter == "" || view.HostLabel(s.Host) == p.hostFilter) &&
		(p.groupFilter == "" || s.Group == p.groupFilter)
}

func (p *picker) scopedAndHidden() (visible, hidden []int) {
	p.baseBuf = slices.Grow(p.baseBuf[:0], len(p.Sessions))
	visible = p.baseBuf
	if p.axqlFilter.active {
		p.syncAXQLStale()
		for i := range p.Sessions {
			s := &p.Sessions[i]
			if p.matchesAXQLFilter(s) {
				visible = append(visible, i)
			}
		}
		p.baseBuf = visible
		return visible, nil
	}
	visible, hidden = p.evalSessionAndPanePresets()
	if p.locations.queryHosts != nil {
		excluded := func(i int) bool { return !p.locations.queryAllowsHost(p.Sessions[i].Host) }
		visible = slices.DeleteFunc(visible, excluded)
		hidden = slices.DeleteFunc(hidden, excluded)
	}
	return visible, hidden
}

func (p *picker) scoped() []int {
	visible, _ := p.scopedAndHidden()
	return visible
}

const minHiddenWorkerIDPrefix = 8

type idMatchKind uint8

const (
	idMatchNone idMatchKind = iota
	idMatchPrefix
	idMatchExact
)

func hasFoldPrefix(s, prefix string) bool {
	return len(s) >= len(prefix) && strings.EqualFold(s[:len(prefix)], prefix)
}

func parseSessionIDQuery(query string) (qHost, qID string, hasHost, ok bool) {
	q := strings.TrimSpace(query)
	if q == "" || strings.ContainsAny(q, " \t\r\n=") {
		return "", "", false, false
	}
	if host, idPart, cut := strings.Cut(q, "/"); cut {
		if host == "" || idPart == "" || strings.Contains(idPart, "/") {
			return "", "", false, false
		}
		return host, idPart, true, true
	}
	return "", q, false, true
}

func strEq(a, b string, fold bool) bool {
	if fold {
		return strings.EqualFold(a, b)
	}
	return a == b
}

func idMatches(cand, query string, fold, allowPrefix bool) idMatchKind {
	if cand == "" {
		return idMatchNone
	}
	if strEq(cand, query, fold) {
		return idMatchExact
	}
	if allowPrefix && (fold && hasFoldPrefix(cand, query) || !fold && strings.HasPrefix(cand, query)) {
		return idMatchPrefix
	}
	return idMatchNone
}

func (p *picker) matchSessionIDQuery(s session.Session, qHost, qID string, hasHost, fold, allowPrefix bool) idMatchKind {
	if s.NonAgent || hasHost && (s.Host == "" || !strEq(s.Host, qHost, fold)) {
		return idMatchNone
	}
	best := idMatches(s.ID, qID, fold, allowPrefix)
	if best < idMatchExact && s.LivePane != "" {
		if verified := p.SessionID(s); verified != "" && verified != session.Key(s) {
			if vHost, vID, cut := strings.Cut(verified, "/"); cut {
				if !hasHost || strEq(vHost, qHost, fold) {
					best = max(best, idMatches(vID, qID, fold, allowPrefix))
				}
			} else {
				best = max(best, idMatches(verified, qID, fold, allowPrefix))
			}
		}
	}
	return best
}

// revealHiddenWorkerByID returns the index of a state-hidden worker in hidden
// when query is an exact Session ID or an unambiguous >=8 char ID prefix across
// all agent sessions currently eligible for this view (base + hidden).
func (p *picker) revealHiddenWorkerByID(base, hidden []int, query string) int {
	if len(hidden) == 0 {
		return -1
	}
	qHost, qID, hasHost, ok := parseSessionIDQuery(query)
	if !ok {
		return -1
	}
	fold := !strings.ContainsFunc(strings.TrimSpace(query), unicode.IsUpper)
	allowPrefix := utf8.RuneCountInString(qID) >= minHiddenWorkerIDPrefix
	exactCount, exactIdx, exactHidden := 0, -1, false
	prefixCount, prefixIdx, prefixHidden := 0, -1, false
	scan := func(indices []int, isHidden bool) {
		for _, idx := range indices {
			switch p.matchSessionIDQuery(p.Sessions[idx], qHost, qID, hasHost, fold, allowPrefix) {
			case idMatchExact:
				exactCount++
				exactIdx, exactHidden = idx, isHidden
			case idMatchPrefix:
				prefixCount++
				prefixIdx, prefixHidden = idx, isHidden
			}
		}
	}
	scan(base, false)
	scan(hidden, true)
	if exactCount == 1 {
		if exactHidden {
			return exactIdx
		}
		return -1
	}
	if exactCount > 1 {
		return -1
	}
	if prefixCount == 1 && prefixHidden {
		return prefixIdx
	}
	return -1
}

func insertSortedIndex(base []int, idx int) []int {
	pos, exists := slices.BinarySearch(base, idx)
	if exists {
		return base
	}
	out := make([]int, 0, len(base)+1)
	out = append(out, base[:pos]...)
	out = append(out, idx)
	out = append(out, base[pos:]...)
	return out
}

func (p *picker) fuzzy(base []int, query string) []int {
	query = strings.TrimSpace(query)
	if query == "" {
		p.matchBuf = append(p.matchBuf[:0], base...)
		return p.matchBuf
	}
	col := p.filterColumn()

	var matches func(string) bool
	if key, value, ok := strings.Cut(query, "="); ok {
		if col >= 0 && key != "" && value != "" {
			column := view.ColumnKey(p.Config, col)
			if column == "tags" || strings.HasPrefix(column, "tag:") {
				p.matchBuf = appendMatches(p.matchBuf[:0], base, func(i int) bool {
					if column != "tags" && !strings.EqualFold(column, "tag:"+key) {
						return false
					}
					return slices.ContainsFunc(p.Sessions[i].Labels, func(label string) bool { return strings.EqualFold(label, query) })
				})
				return p.matchBuf
			}
		}
		q := strings.ToLower(query)
		matches = func(text string) bool { return strings.Contains(strings.ToLower(text), q) }
	} else if p.mode == mNormal {
		pattern := fuzzy.Compile(query)
		matches = pattern.Matches
	}
	if matches != nil {
		p.matchBuf = appendMatches(p.matchBuf[:0], base, func(i int) bool { return matches(p.columnFilterTextFor(i, col)) })
		return p.matchBuf
	}
	p.matchBuf = fuzzy.RankAppend(p.matchBuf[:0], query, base, 0, func(i int) string { return p.columnFilterTextFor(base[i], col) })
	return p.matchBuf
}

const filterAllKey = "*"

func (p *picker) filterColumn() int {
	if p.filterKey == filterAllKey {
		return -1
	}
	n := view.NumCols(p.Config)
	if n == 0 {
		return 0
	}
	if p.filterKey != "" {
		if idx := view.ColumnIndex(p.Config, p.filterKey); idx >= 0 {
			return idx
		}
	}
	if p.filterCol >= 0 && p.filterCol < n {
		return p.filterCol
	}
	return clamp(p.selCol, 0, n-1)
}

func (p *picker) filterColumnLabel() string {
	if p.filterKey == filterAllKey {
		return "all"
	}
	if lab := view.ColumnLabel(p.Config, p.filterColumn()); lab != "" {
		return lab
	}
	return "column"
}

func (p *picker) columnFilterTextFor(i, col int) string {
	if p.rowText == nil {
		p.rowText = map[columnTextKey]string{}
	}
	s := &p.Sessions[i]
	sk := sessionKey(s)
	key := columnTextKey{sk, col}
	if t, ok := p.rowText[key]; ok {
		return t
	}
	var t string
	m := p.Meta[sk]
	if col < 0 {
		n := view.NumCols(p.Config)
		parts := make([]string, 0, n+7)
		for c := 0; c < n; c++ {
			if v := view.ColumnFilterText(p.Config, p.Models, *s, m, c); v != "" {
				parts = append(parts, v)
			}
		}
		parts = append(parts, s.Name, s.Title, view.TildePath(s.Dir), s.Dir,
			strings.Join(s.Labels, " "), s.ID, s.Harness, s.Process, cmp.Or(m.Mux, s.Mux), m.LocationPath)
		if s.Host != "" {
			parts = append(parts, sk)
		}
		if s.LivePane != "" {
			if verified := p.SessionID(*s); verified != "" && verified != s.ID && verified != sk {
				parts = append(parts, verified)
			}
		}
		if s.Format == "antigravity" || s.Harness == "agy" {
			parts = append(parts, "antigravity")
		}
		t = strings.Join(parts, " ")
	} else {
		t = view.ColumnFilterText(p.Config, p.Models, *s, m, col)
	}
	p.rowText[key] = t
	return t
}

func (p *picker) content(base []int, query string) []int {
	query = strings.TrimSpace(query)
	if query == "" {
		p.matchBuf = append(p.matchBuf[:0], base...)
		return p.matchBuf
	}
	p.matchBuf = appendMatches(p.matchBuf[:0], base, func(i int) bool {
		s := &p.Sessions[i]
		source := localSearch
		if s.Host != "" {
			source = remoteSearch
		}
		found := p.searches[source]
		return found.query == query && found.hits[sessionKey(s)]
	})
	return p.matchBuf
}

// DiscoverLocal returns only agent rows and native locators for restore.
func (u *HostUpdate) DiscoverLocal(mx mux.Multiplexer, pre *mux.Inventory, err error, includePanes bool) ([]session.Session, map[string]string) {
	c := service.Catalog{Sessions: u.Sessions, Inventory: pre, InventoryErr: err}
	c.Discover(context.Background(), u.Config, mx)
	return u.buildRows(c, includePanes)
}

func (u *HostUpdate) buildRows(c service.Catalog, includePanes bool) ([]session.Session, map[string]string) {
	projection := c.Project(u.Config.HarnessNames(), u.RemoteState, includePanes)
	u.Inventory, u.InventoryErr, u.OMPViews = projection.Inventory, projection.InventoryErr, projection.OMPViews
	targets := projection.Targets
	u.Targets = &targets
	u.Sessions, u.Meta = projection.Rows()
	return projection.Sessions, projection.Locators
}

func (p *picker) kickReindex() {
	if p.loading || p.reindexInFlight || p.reindexReady == nil || time.Since(p.lastReindex) < reindexInterval {
		return
	}
	p.reindexInFlight = true
	ready, scan := p.reindexReady, p.reindexTask()
	go func() { ready <- scan() }()
}

// Capture the inputs on the picker thread for either a background scan or a
// synchronous refresh before returning from a modal.
func (p *picker) reindexTask() func() HostUpdate {
	return p.reindexTaskWith(p.Reindex)
}

func (p *picker) reindexTaskWith(load func() HostUpdate) func() HostUpdate {
	p.lastReindex = time.Now()
	// Only a refresh already in flight can predate a successful write.
	// The next full load must reflect later CLI and service edits too.
	if load != nil {
		clear(p.archiveEdits)
	}
	planRestore := p.PlanRestore
	var update HostUpdate
	if load == nil {
		update = HostUpdate{Sessions: slices.Clone(p.Sessions), Config: p.Config, RemoteState: p.RemoteState, RemoteLocations: p.RemoteLocations, Hosts: p.Hosts}
	}
	revision, mx := p.locations.revision, p.mx
	return func() HostUpdate {
		if load != nil {
			update = load()
		} else {
			c := service.RefreshCatalogWithMux(update.Config, mx, update.Sessions)
			update.Sessions, update.Inventory, update.InventoryErr = c.Sessions, c.Inventory, c.InventoryErr
		}
		if update.Err == nil {
			update.metadataApplied = true
			update.locationRevision = revision
			agents, loc := update.DiscoverLocal(mx, update.Inventory, update.InventoryErr, true)
			if mx != nil && update.Inventory != nil && update.InventoryErr == nil {
				update.rememberedLocations, update.rememberedLocationsErr = (service.Catalog{Inventory: update.Inventory}).Locations()
				if planRestore != nil {
					update = update.WithRestorePlan(planRestore(update.Config, agents, loc, update.Inventory))
				}
			}
		}
		return update
	}
}

func localSessionsChanged(prev, next []session.Session) bool {
	type stamp struct {
		file string
		last time.Time
		at   time.Time
	}
	old := make(map[string]stamp, len(prev))
	for _, s := range prev {
		if s.Host == "" && !s.NonAgent {
			old[s.ID] = stamp{file: s.File, last: s.Last, at: s.TranscriptAt}
		}
	}
	count := 0
	for _, s := range next {
		if s.Host != "" || s.NonAgent {
			continue
		}
		count++
		if prevStamp, ok := old[s.ID]; !ok || prevStamp.file != s.File || !prevStamp.last.Equal(s.Last) || !prevStamp.at.Equal(s.TranscriptAt) {
			return true
		}
	}
	return count != len(old)
}

func (p *picker) applyReindex(rr HostUpdate) {
	if rr.Err != nil {
		p.notice = rr.Err.Error()
		return
	}
	if (rr.Inventory != nil || rr.metadataApplied) && rr.locationRevision != p.locations.revision {
		// A queued index can predate a move, a host report or a metadata
		// write. Its rows are stale even without a local mux.
		return
	}
	previous := p.locations.native
	if rr.Sessions != nil {
		rr.Sessions = service.CatalogRows(rr.Sessions, rr.metadataApplied)
		p.syncLogicalLocations(rr.Sessions, true)
	}
	p.RemoteState, p.Hosts, p.RemoteLocations = rr.RemoteState, rr.Hosts, rr.RemoteLocations
	p.syncLocationPeers()
	if rr.Inventory != nil {
		p.Targets, p.OMPViews, p.InventoryErr = rr.Targets, rr.OMPViews, rr.InventoryErr
		p.applyLocationsWithRecords(rr.Inventory, rr.InventoryErr, rr.rememberedLocations, rr.rememberedLocationsErr)
	} else {
		if rr.metadataApplied && p.Inventory != nil {
			p.Targets, p.OMPViews, p.Inventory = nil, nil, nil
			p.locations.native, p.locations.nonAgentPanes, p.locations.live = nil, nil, nil
			p.locations.otherLocal = nil
		}
		p.locations.rebuild()
	}
	if rr.Sessions == nil {
		if p.queryHostKeys != nil {
			p.locations.rebuild()
			p.recompute()
		}
		return
	}
	if p.gesture.target == "column" {
		p.cancelMouse()
	}
	ref := p.cursorRef()
	sortKey := view.ColumnKey(p.Config, p.sortCol)
	selKey := view.ColumnKey(p.Config, p.selCol)
	if !p.prefsMod.IsZero() && p.mode == mNormal {
		if mod := prefsModTime(); !mod.IsZero() && !mod.Equal(p.prefsMod) {
			prefs := loadPrefs()
			p.prefsMod = mod
			p.applyLoadedPrefs(prefs)
			if prefs.SortCol != "" {
				sortKey = view.ColKey(prefs.SortCol)
				if prefs.SortDesc != nil {
					p.sortDesc = *prefs.SortDesc
				}
			}
			p.locations.rebuild()
		}
	}
	if rr.hasRestorePlan {
		p.restoreChecked = true
		p.RestorePlan = rr.RestorePlan
	}
	prevPickerCfg := p.Config.Picker
	p.Config = rr.Config
	p.syncConfigPresets(prevPickerCfg)
	p.applySavedColLayout()
	prevSessions := p.Sessions
	p.Sessions = rr.Sessions
	if rr.Meta != nil {
		p.Meta = maps.Clone(rr.Meta)
		p.reconcileModes()
	}
	for i := range p.Sessions {
		s := &p.Sessions[i]
		key := session.Key(*s)
		p.reconcileRename(key, s)
		if edit, ok := p.archiveEdits[key]; ok && edit.owner == s.ArchiveOwner {
			s.Archived, s.ArchivedAt = edit.archived, edit.archivedAt
		}
		if row, ok := p.Meta[key]; ok {
			row.Archived = s.Archived
			p.Meta[key] = row
		}
	}
	p.applyExpandedCols()
	p.restoreColumns(sortKey, selKey)
	p.rowText = map[columnTextKey]string{}
	if fresh, ok := sessionByKey(ref.sessionKey, p.Sessions); ok {
		query := ""
		var inventory *mux.Inventory
		refreshScreen := fresh.LivePane != "" && rr.Inventory != nil && rr.locationRevision == p.locations.revision
		if refreshScreen {
			query = p.previewQuery()
			if rr.InventoryErr == nil {
				inventory = rr.Inventory
			}
		}
		if cached, ok := p.previewCache[previewID{key: ref.sessionKey, query: query}]; ok && (refreshScreen || !cached.rev.same(fresh)) {
			p.kickPreviewFetch(fresh, query, inventory)
		}
	}
	if p.openStamp != 0 && p.updateUnread(false, previous) {
		p.saveCurrentPrefs()
	}
	p.applySort()
	if p.locations.presetFilterActive || p.locations.presetGroupActive {
		p.locations.rebuild()
	}
	p.recomputeKeeping(ref)
	if p.axqlFilter.active {
		p.kickAXQLRefresh(false)
	}
	if localSessionsChanged(prevSessions, p.Sessions) {
		p.armSearch(localSearch)
	}
}

func (p *picker) applyHostUpdate(hu HostUpdate) {
	// A pending scan can predate this peer report even without a local mux.
	p.locations.revision++
	hu.locationRevision = p.locations.revision
	c := service.Catalog{Sessions: p.Sessions}
	if p.Inventory != nil && !p.locations.unavailable {
		c.Inventory, c.OMPViews = p.Inventory, p.OMPViews
	}
	c.MergeHosts(hu.Sessions, hu.Config.HarnessNames())
	hu.buildRows(c, true)
	if p.loading && len(hu.Sessions) > 0 {
		p.loading = false
	}
	p.applyReindex(hu)
}

func (p *picker) syncLocationPeers() {
	l := &p.locations
	if p.queryHostKeys != nil {
		l.queryHosts = p.resolveQueryHosts(p.queryHostKeys)
	}
	hosts := make([]string, 0, len(p.Hosts)+1)
	seen := map[string]bool{}
	l.sessionHosts = l.sessionHosts[:0]
	for _, h := range p.Hosts {
		appendUniqueStr(&hosts, seen, h.Name)
		// Keep an empty selected peer scoped during refresh, never fall back to All.
		selected := l.selected.remoteHostGroup() && l.selected.sectionHeader == h.Name
		if selected || h.State == view.HostOnline && h.Sessions > 0 {
			l.sessionHosts = append(l.sessionHosts, h.Name)
		}
	}
	if len(hosts) == 0 && len(p.Config.Hosts) > 0 {
		appendUniqueStr(&hosts, seen, "local")
		for _, h := range p.Config.Hosts {
			appendUniqueStr(&hosts, seen, h.Name)
		}
	}
	l.hosts = hosts
	l.otherRemote = nil
	if len(p.RemoteLocations) == 0 {
		l.remoteRecords = nil
		l.remoteLive = nil
		return
	}
	l.remoteRecords = make(map[string]RemoteLocation, len(p.RemoteLocations))
	l.remoteLive = make(map[string]mux.Location)
	for _, rec := range p.RemoteLocations {
		if rec.Host == "" || rec.SessionID == "" {
			continue
		}
		l.remoteRecords[rec.Key()] = rec
		for _, id := range rec.Agents {
			if id == "" {
				continue
			}
			if prev, ok := l.remoteLive[id]; !ok || !prev.IsTarget() && rec.IsTarget() {
				l.remoteLive[id] = rec.Location
			} else if rec.IsTarget() && rec.Key() != prev.Key() {
				if l.otherRemote == nil {
					l.otherRemote = make(map[string][]mux.Location)
				}
				l.otherRemote[id] = append(l.otherRemote[id], rec.Location)
			}
		}
	}
}

func (p *picker) applyInitialLoad(v View, recordOpen bool) {
	p.View = v
	p.resetPresetRegistry()
	p.applyPresetDefaults(p.loadedRawPrefs)
	p.syncLogicalLocations(p.Sessions, true)
	p.syncLocationPeers()
	if v.Inventory != nil {
		p.applyLocations(v.Inventory, v.InventoryErr)
	} else {
		p.locations.rebuild()
	}
	// Live Locations already limits membership. Don't silently intersect it
	// with Top-level on every launch; a running delegate is a Session too.
	p.applyLiveLocationsDefaultState()
	if p.Meta == nil {
		p.Meta = map[string]view.RowMeta{}
	}
	p.applySavedColLayout()
	p.applyExpandedCols()
	p.loading = false

	p.km = keys.Build(p.Config.Keys)
	p.sortCol = view.DefaultSortCol(p.Config)
	p.sortDesc = view.DefaultDescFor(p.Config, p.sortCol)
	if p.savedSortCol != "" {
		if idx := view.ColumnIndex(p.Config, view.ColKey(p.savedSortCol)); idx >= 0 {
			p.sortCol = idx
			if p.savedSortDesc != nil {
				p.sortDesc = *p.savedSortDesc
			} else {
				p.sortDesc = view.DefaultDescFor(p.Config, p.sortCol)
			}
		}
	}
	p.selCol = max(0, p.sortCol)

	p.updateUnread(recordOpen, nil)
	if p.notice == "" {
		if n := update.Notice(); n != nil {
			p.notice = view.ANSI("1;36", "↑ ") + view.ANSI("2", n.Message)
		}
	}
	if recordOpen {
		p.saveCurrentPrefs()
	}
	p.applySort()
	p.recompute()
	p.selectOpeningSession()
	p.buildPreview()
}

// A quiet transcript is not a stop, and previewing a stop is not a visit.
// Keep reported stops until the session is entered or resumes work.
func (p *picker) updateUnread(digest bool, previous map[string]mux.Pane) bool {
	since := p.prevOpen
	if since.IsZero() {
		since = time.Unix(p.openStamp, 0)
	}
	changed := false
	var done, failed, needs int
	alive := make(map[string]struct{}, len(p.Sessions))
	for _, s := range p.Sessions {
		if s.NonAgent {
			continue
		}
		key := session.Key(s)
		alive[key] = struct{}{}
		pending := p.unread[key]
		m := p.Meta[key]
		attention := needsAttention(m.Waiting)
		pane := p.locations.native[key]
		observed := p.screenWait[key]
		if !observed.IsZero() && (!pane.ScreenInput || !attention) && !p.locations.unavailable {
			delete(p.screenWait, key)
			if pending.Equal(observed) {
				delete(p.unread, key)
				pending = time.Time{}
			}
			changed = true
		}
		if isWorking(m) && !attention && !m.Done && !m.Failed {
			if !pending.IsZero() {
				delete(p.unread, key)
				changed = true
			}
			continue
		}
		event := m.TerminalAt
		if event.IsZero() {
			event = m.StoppedAt
		}
		if event.IsZero() {
			prev := previous[key]
			switch {
			case pane.ScreenInput && attention:
				// A visible approval has no native clock. Keep its first sighting
				// across visits; polling the same prompt isn't a new request.
				event = observed
				if event.IsZero() {
					if p.screenWait == nil {
						p.screenWait = map[string]time.Time{}
					}
					event = time.Now()
					p.screenWait[key] = event
					changed = true
				}
			case prev.AgentStatus == "working" && prev.ID == pane.ID && (pane.AgentStatus == "idle" || attention || m.Done || m.Failed):
				// A mux without event times can still report an actual transition.
				event = time.Now()
			case attention || m.Done || m.Failed:
				event = s.Last
				if event.IsZero() && pending.IsZero() && s.LastOpened.IsZero() {
					event = time.Now()
				}
			}
		}
		liveStop := m.State == state.Live && !m.StoppedAt.IsZero()
		if liveStop && !attention && pending.After(event) {
			delete(p.unread, key)
			pending = time.Time{}
			changed = true
		}
		if (attention || liveStop || event.After(since)) && event.After(s.LastOpened) && event.After(pending) {
			if p.unread == nil {
				p.unread = make(map[string]time.Time)
			}
			p.unread[key] = event
			changed = true
			if digest && !p.prevOpen.IsZero() && event.After(since) {
				switch {
				case attention:
					needs++
				case m.Failed:
					failed++
				case m.Done:
					done++
				}
			}
		} else if !pending.IsZero() && !pending.After(s.LastOpened) {
			delete(p.unread, key)
			changed = true
		}
	}
	for _, m := range []map[string]time.Time{p.unread, p.screenWait} {
		for key := range m {
			if _, ok := alive[key]; !ok {
				delete(m, key)
				changed = true
			}
		}
	}
	if !digest || needs+failed+done == 0 {
		return changed
	}
	var parts []string
	if needs > 0 {
		parts = append(parts, view.ANSI("1;31", strconv.Itoa(needs)+" need"+singularS(needs)+" you"))
	}
	if failed > 0 {
		parts = append(parts, view.ANSI("1;31", strconv.Itoa(failed)+" failed"))
	}
	if done > 0 {
		parts = append(parts, view.ANSI("1;36", strconv.Itoa(done)+" finished"))
	}
	p.notice = view.ANSI("1;33", "● ") + view.ANSI("2", "while you were away: ") + strings.Join(parts, view.ANSI("2", " · "))
	return changed
}

func singularS(n int) string {
	if n == 1 {
		return "s"
	}
	return ""
}

func (p *picker) finish() Choice {
	p.syncAXQLDraft()
	p.persistAXQLDraft()
	if !p.loading {
		changed := p.rememberTarget()
		if s, ok := p.cur(); ok && !s.NonAgent && session.Key(s) != p.lastSession {
			p.lastSession = session.Key(s)
			changed = true
		}
		if changed {
			p.saveCurrentPrefs()
		}
	}
	p.choice.OMPViews = p.OMPViews
	p.choice.Config = p.Config
	p.choice.Hosts = p.Hosts
	p.choice.Sessions = p.Sessions
	return p.choice
}

func (p *picker) rowSession(mi int) (session.Session, bool) {
	if mi < 0 || mi >= len(p.matches) || p.matches[mi] < 0 {
		return session.Session{}, false
	}
	return p.Sessions[p.matches[mi]], true
}

func (p *picker) rowHeader(mi int) (groupRow, bool) {
	if mi < 0 || mi >= len(p.matches) || p.matches[mi] >= 0 {
		return groupRow{}, false
	}
	return p.groupRows[-p.matches[mi]-1], true
}

func (p *picker) cur() (session.Session, bool) { return p.rowSession(p.cursor) }

func sessionByKey(key string, sessions []session.Session) (session.Session, bool) {
	for _, s := range sessions {
		if session.Key(s) == key {
			return s, true
		}
	}
	return session.Session{}, false
}

func (p *picker) summarize() {
	totalAgents := 0
	p.attention = 0
	clear(p.locations.activity)
	hasUnread := len(p.unread) > 0
	for i := range p.Sessions {
		s := &p.Sessions[i]
		if s.NonAgent {
			continue
		}
		totalAgents++
		if !hasUnread {
			continue
		}
		key := sessionKey(s)
		if ts, ok := p.unread[key]; ok && !ts.IsZero() && ts.After(s.LastOpened) {
			activity := locationUnread
			if needsAttention(p.Meta[key].Waiting) {
				p.attention++
				activity = locationNeedsInput
			}
			p.locations.markActivity(key, activity)
		}
	}
	p.summary = view.Metrics{Total: totalAgents, ShowCost: view.ColumnIndex(p.Config, "cost") >= 0}
	if hasUnread {
		for _, record := range p.locations.records {
			for _, key := range record.Latest {
				if _, live := p.locations.native[key]; !live && !p.unread[key].IsZero() {
					p.locations.markLocation(record.Location, locationUnread)
					break
				}
			}
		}
	}
	for _, i := range p.matches {
		s := &p.Sessions[i]
		if s.NonAgent {
			p.summary.Panes++
			continue
		}
		m := p.Meta[sessionKey(s)]
		if m.NonAgent {
			p.summary.Panes++
			continue
		}
		p.summary.Sessions++
		if p.summary.ShowCost {
			if cost := view.Cost(*s, p.Models); cost > 0 {
				p.summary.Cost += cost
			}
		}
		if m.State == state.Live {
			p.summary.Live++
		}
	}
}

var loadSpinner = []string{"⠋", "⠙", "⠹", "⠸", "⠼", "⠴", "⠦", "⠧", "⠇", "⠏"}

func (p *picker) listHeight() int {
	if p.sc == nil {
		return 24
	}
	return max(p.geometry().list.h, 1)
}

func (p *picker) emptyStateLines() []string {
	if p.loading || len(p.matches) > 0 {
		return nil
	}
	if p.locations.selected != (locationRow{}) || p.locations.query != "" || len(p.Sessions) > 0 {
		return p.filteredEmptyLines()
	}
	return []string{view.ANSI("2", "No sessions yet"), hintKey(cmp.Or(p.km.Key(keys.New), "c"), "start a session", false)}
}

// Refresh notices must not hide the reason a selection was rejected.
func (p *picker) currentNotice() string {
	return cmp.Or(p.rejection, p.notice)
}

func (p *picker) footerLine() string {
	if p.gesture.target == "move" {
		return "  " + view.ANSI("1;36", p.dropHint())
	}
	if p.gesture.target == "column" {
		return "  " + view.ANSI("1;36", fmt.Sprintf("%s width %d", view.ColumnLabel(p.Config, p.gesture.index), view.ColumnWidth(p.Config, p.gesture.index)))
	}
	if notice := p.currentNotice(); notice != "" {
		if len(p.matches) == 0 {
			return ""
		}
		return "  " + notice
	}
	if alert := p.actionAlert(); alert != "" && !p.toolbarFitsAlert() {
		return "  " + alert
	}
	s, ok := p.cur()
	if !ok {
		return ""
	}
	frame := p.frame
	if view.ColumnIndex(p.Config, "spin") >= 0 {
		frame = -1
	}
	return "  " + view.FooterLine(p.Meta[session.Key(s)], s.Last, frame)
}

func (p *picker) flash(message string) {
	p.flashText = view.ANSI("1;32", message)
	p.flashUntil = time.Now().Add(2200 * time.Millisecond)
}

func (p *picker) toolbarAlert() string {
	if notice := p.currentNotice(); notice != "" {
		if strings.Contains(notice, "\x1b[") {
			return notice
		}
		return view.ANSI("1;33", notice)
	}
	if alert := p.actionAlert(); alert != "" {
		return alert
	}
	return p.restoreBannerText()
}

func (p *picker) toolbarFitsAlert() bool {
	if p.sc == nil {
		return false
	}
	w := p.geometry().toolbar.w
	seg := p.sessionsToolbarSegment()
	if seg == "" {
		return w >= 12
	}
	return w >= view.Width("  "+seg)+14
}

func (p *picker) rowLine(mi, w int) string {
	if g, ok := p.rowHeader(mi); ok {
		return p.headerLine(g, mi, w)
	}
	s, ok := p.rowSession(mi)
	if !ok {
		return ""
	}
	key := session.Key(s)
	m := p.Meta[key]
	if s.NonAgent || m.NonAgent {
		m.NonAgent = true
		m.Unread = false
		m.History = false
	} else {
		m.Unread = p.unread[key].After(s.LastOpened)
		m.History = p.locations.historyRow(key) && m.State != state.Live
	}
	row := view.Row(p.Config, p.Models, s, m, p.frame)
	marked := p.marks[key] || p.inVisual(mi)
	mark, sep := " ", " "
	if marked {
		mark = view.ANSI("1;35", "+")
	} else if mi == p.cursor {
		// Match the origin arrow's baseline when both markers face each other.
		mark = view.ANSI("1;36", "→")
	}
	if key == p.selfID && key != "" {
		sep = view.ANSI("1;36", "←")
	}
	if m.Unread && view.ColumnIndex(p.Config, "spin") < 0 {
		dot := view.StatusIcon(m, p.frame)
		if mark == " " {
			mark = dot
		} else {
			sep = dot
		}
	}
	body := view.CellWindow(mark+sep+row, p.listLeft, w)
	if mi == p.cursor {
		return view.HighlightRow(body, w, !p.previewFocused && !p.locations.focused)
	}
	if marked {
		return view.HighlightRow(body, w, false)
	}
	return body
}

func (p *picker) headerLine(g groupRow, mi, w int) string {
	arrow := "▾"
	if g.collapsed {
		arrow = "▸"
	}
	agentN := len(g.members) - g.panes
	var counts []string
	if agentN > 0 || g.panes == 0 {
		counts = append(counts, strconv.Itoa(agentN)+" session"+plural(agentN))
	}
	if g.panes > 0 {
		counts = append(counts, strconv.Itoa(g.panes)+" pane"+plural(g.panes))
	}
	info := strings.Join(counts, " · ")
	var phase []string
	for _, status := range []struct {
		n            int
		label, color string
	}{{g.working, "working", "32"}, {g.waiting, "waiting", "36"}, {g.doneResident, "done-resident", "36"}, {g.idle, "idle", "2"}, {g.concluded, "concluded", "2"}} {
		if status.n > 0 {
			phase = append(phase, view.ANSI(status.color, strconv.Itoa(status.n)+" "+status.label))
		}
	}
	if len(phase) > 0 {
		info += " · " + strings.Join(phase, " / ")
	} else if g.live > 0 {
		info += " · " + view.ANSI("32", strconv.Itoa(g.live)+" live")
	}
	if g.cost > 0 && view.ColumnIndex(p.Config, "cost") >= 0 {
		info += " · " + view.CostShort(g.cost)
	}
	if !g.latest.IsZero() {
		info += " · " + view.Age(g.latest)
	}
	text := " " + view.ANSI("1;36", arrow+" "+g.label) + "  " + view.ANSI("2", info)
	if mi == p.cursor {
		return view.HighlightRow(view.ANSI("1;36", "›")+text, w, !p.previewFocused && !p.locations.focused)
	}
	return view.Fit(" "+text, w)
}

func plural(n int) string {
	if n == 1 {
		return ""
	}
	return "s"
}

func (p *picker) promptLine() string {
	switch p.mode {
	case mFilter:
		return view.ANSI("1;36", "  filter "+p.filterColumnLabel()+" ❯ ") + p.query + "\x1b[7m \x1b[0m"
	case mContent:
		return view.ANSI("1;36", "  search ❯ ") + p.query + "\x1b[7m \x1b[0m"
	}

	return p.hintLine()
}

func (p *picker) hostControlSegment() string {
	if len(p.Hosts) <= 1 && p.hostFilter == "" {
		return ""
	}
	if p.hostFilter == "" {
		return view.ANSI("2", "Host: ") + view.ANSI("36", "↻ ") + "All"
	}
	val := view.ANSI("1;36", p.hostFilter)
	for _, h := range p.Hosts {
		if h.Name == p.hostFilter {
			val = view.MachineTag(h)
			break
		}
	}
	return view.ANSI("2", "Host: ") + view.ANSI("36", "↻ ") + val
}

func (p *picker) statusSegment() string {
	if p.loading {
		if !p.loadingSince.IsZero() && time.Since(p.loadingSince) < tick {
			return ""
		}
		return view.ANSI("36", loadSpinner[p.frame%len(loadSpinner)]) + " " + view.ANSI("2", "loading sessions…")
	}
	// Global scope bar: Host + Mux scope filters (narrowing both Locations & Sessions)
	// plus attention alert and active mode badges.
	var segs []string
	if hostSeg := p.hostControlSegment(); hostSeg != "" {
		segs = append(segs, hostSeg)
	}
	if label := p.muxControlLabel(); label != "" {
		if p.locations.muxFilter != "" {
			segs = append(segs, view.ANSI("2", "Client: ")+view.ANSI("36", "↻ ")+view.ANSI("1;36", label))
		} else if primary, extra, ok := strings.Cut(label, " +"); ok {
			segs = append(segs, view.ANSI("2", "Client: ")+view.ANSI("36", "↻ ")+view.ANSI("1", primary)+view.ANSI("2", " +"+extra))
		} else {
			segs = append(segs, view.ANSI("2", "Client: ")+view.ANSI("36", "↻ ")+label)
		}
	} else if backend := p.singleMuxLabel(); backend != "" {
		segs = append(segs, view.ANSI("2", "Client: "+backend))
	}
	if n := p.attention; n > 0 {
		segs = append(segs, view.ANSI("1;31", "⚑ "+strconv.Itoa(n)+" need"+singularS(n)+" you"))
	}
	if p.visual >= 0 {
		segs = append(segs, view.ANSI("1;33", "visual:"+strconv.Itoa(len(p.visualSessions()))))
	}
	if n := len(p.marks); n > 0 {
		segs = append(segs, view.ANSI("1;35", "sel:"+strconv.Itoa(n)))
	}
	if p.awaitingBind {
		segs = append(segs, view.ANSI("1;33", "bind▸"))
	}
	return strings.Join(segs, "  ")
}

// sessionsToolbarSegment renders Session-pane view controls (State filter +
// Group organization + active Session query/fold indicators) on row y=1.
func (p *picker) hasNonAgentPanes() bool {
	return slices.ContainsFunc(p.Sessions, func(s session.Session) bool { return s.NonAgent })
}

func (p *picker) panesToolbarLabel() string {
	return "Panes: ↻ " + p.panesPresetLabel()
}

func (p *picker) toggleNonAgentPanes() {
	p.choosePanesOrToggle()
}

func (p *picker) stateShortcutKey() string {
	key := p.km.Key(keys.Scope)
	if key == "" || (p.locations.focused && key == "t") {
		return ""
	}
	return key
}

func (p *picker) hiddenSubagentsLabel() string {
	if p.hiddenSubagents <= 0 {
		return ""
	}
	label := fmt.Sprintf("%d subagent%s hidden", p.hiddenSubagents, plural(p.hiddenSubagents))
	if key := p.stateShortcutKey(); key != "" {
		label += " (" + key + ")"
	}
	return label
}

func (p *picker) sessionsToolbarSegment() string {
	if p.loading {
		return ""
	}
	stateSeg := view.ANSI("2", "State: ") + view.ANSI("36", "↻ ") + p.stateLabel()
	if p.axqlFilter.active {
		stateSeg = view.ANSI("2", "State: (AXQL)")
	}
	segs := []string{
		stateSeg,
		view.ANSI("2", "Group: ") + view.ANSI("36", "↻ ") + p.presetGroupLabel(p.groupBy),
	}
	if p.hasNonAgentPanes() || p.hideNonAgentPanes || p.hasCustomPanesConfig() {
		status := p.panesPresetLabel()
		if p.hideNonAgentPanes {
			status = view.ANSI("2", status)
		} else if p.resolvePanesPresetID() != pickerview.PanesOn {
			status = view.ANSI("1;36", status)
		}
		segs = append(segs, view.ANSI("2", "Panes: ")+view.ANSI("36", "↻ ")+status)
	}
	if seg := p.filtersToolbarSegment(); seg != "" {
		segs = append(segs, seg)
	}
	if hidden := p.hiddenSubagentsLabel(); hidden != "" {
		segs = append(segs, view.ANSI("2", hidden))
	}
	if p.groupFilter != "" {
		segs = append(segs, view.ANSI("1;35", "group:"+p.groupFilter))
	}
	if p.groupBy != "" && p.mode == mNormal {
		folded := 0
		for _, g := range p.groupRows {
			if g.collapsed {
				folded++
			}
		}
		if folded > 0 {
			segs = append(segs, view.ANSI("2", fmt.Sprintf("%d folded", folded)))
		}
	}
	switch p.committed {
	case mFilter:
		segs = append(segs, view.ANSI("1;36", "filter:"+p.filterColumnLabel()+":"+p.query))
	case mContent:
		segs = append(segs, view.ANSI("1;36", "search:"+p.query))
	}
	if seg := p.axqlToolbarSegment(); seg != "" {
		segs = append(segs, seg)
	}
	return strings.Join(segs, "  ")
}

func (p *picker) sessionsToolbarLine(w int) string {
	seg := p.sessionsToolbarSegment()
	alert := p.toolbarAlert()
	if seg == "" {
		if alert == "" {
			return ""
		}
		return view.Fit("  "+alert, w)
	}
	left := "  " + seg
	if alert == "" {
		return view.Fit(left, w)
	}
	leftW := view.Width(left)
	avail := w - leftW - 3
	if avail < 12 {
		return view.Fit(left, w)
	}
	right := view.Fit(alert, avail)
	gap := max(2, w-leftW-view.Width(right)-1)
	return left + strings.Repeat(" ", gap) + right
}

func isWorking(m view.RowMeta) bool {
	return m.Activity == state.Working || m.Waiting == "children"
}

func needsAttention(waiting string) bool {
	return waiting == "input" || waiting == "auth" || waiting == "done"
}

func hintKey(key, label string, hot bool) string {
	if hot {
		return view.ANSI("1", key) + view.ANSI("2", " "+label)
	}
	return view.ANSI("2", key+" "+label)
}

func (p *picker) keyPair(a, b keys.Action) string {
	x, y := p.km.Key(a), p.km.Key(b)
	if x == "" || y == "" {
		return x + y
	}
	return x + "/" + y
}

func (p *picker) locationRemovalHints(add func(string, string), rows []locationRow) {
	if len(rows) == 0 {
		return
	}
	verb := "hide"
	if !p.locations.unavailable {
		for _, r := range rows {
			if r.remote() {
				continue
			}
			verb = "forget"
			if !r.closed {
				verb = "close"
				break
			}
		}
	}
	if p.locations.hasSelection() {
		verb = fmt.Sprintf("%s %d", verb, len(rows))
	}
	add("x", verb)
	add(p.km.Key(keys.ToggleArchived), "hide")
}

func (p *picker) locationSelectionHints(add func(string, string)) {
	add(p.km.Key(keys.Yank), "copy IDs")
	p.locationRemovalHints(add, p.locations.selectedLocations())
	add("esc", "clear selection")
	if p.locations.visualKey != "" {
		add(p.km.Key(keys.Visual), "mark range")
	} else {
		add(p.km.Key(keys.Visual), "select")
	}
	add(p.km.Key(keys.Mark), "mark")
	add(p.keyPair(keys.Down, keys.Up), "↓/↑")
}

func (p *picker) locationNormalHints(add func(string, string), nextIdx func() int) int {
	createIndex := -1
	enter := p.locationEnterAction()
	if enter == enterFocus {
		add("enter", enter)
		if !p.locations.typing {
			add(p.km.Key(keys.New), "new session")
		}
	}
	if !p.locations.typing && !p.loading {
		if parent, kind := p.locations.creation(); kind != "" {
			label := "new " + kind
			if parent.SessionID != "" {
				label += " in " + locationRow{Location: parent}.label()
			}
			createIndex = nextIdx()
			add("t", label)
		}
		if p.locations.canForgetUnused() {
			add("x", "forget unused")
		}
		if p.locations.selected.filterKey == "" {
			if enter != enterFocus {
				add(p.km.Key(keys.New), "new session")
			}
			if n := p.restoreCount(); n > 0 {
				add(p.km.Key(keys.Restore), fmt.Sprintf("restore %d", n))
			}
		}
		if foldLbl := p.locations.foldHint(); foldLbl != "" {
			add(p.km.Key(keys.Fold), foldLbl)
		}
		if len(p.locations.visible) > 0 {
			add(p.km.Key(keys.Visual), "select")
			if p.locations.selected.SessionID != "" {
				add(p.km.Key(keys.Mark), "mark")
			}
		}
	}
	if !p.locations.typing && (len(p.locations.browsableMuxes()) > 1 || p.locations.muxFilter != "") {
		add(p.km.Key(keys.MuxFilter), "Client:"+cmp.Or(p.locations.muxFilter, "all"))
	}
	if enter != enterFocus && (enter != enterNew || p.locations.typing || p.km.Key(keys.New) == "") {
		add("enter", enter)
	}
	if p.locations.typing {
		add("esc", "clear")
		return createIndex
	}
	if len(p.presetLocationGroupDims()) > 1 {
		add(p.km.Key(keys.GroupBy), "group:"+strings.ToLower(p.presetLocGroupLabel(p.locations.effectiveGroupBy())))
	}
	filterHint := "filters"
	if n := p.activeFiltersCount(); n > 0 {
		filterHint = fmt.Sprintf("filters:%d", n)
	}
	add(p.km.Key(keys.Filters), filterHint)
	add(p.km.Key(keys.Filter), "filter")
	add(p.km.Key(keys.Search), "search")
	if p.locations.hasFoldableParents() && p.locations.query == "" {
		add(p.keyPair(keys.CollapseAll, keys.ExpandAll), "fold all")
	}
	r := p.locations.selected
	if r.SessionID != "" && len(p.locations.visible) > 0 {
		p.locationRemovalHints(add, []locationRow{r})
	}
	add(p.km.Key(keys.ToggleClosed), p.locations.closedHint())
	add("g/G", "all/end")
	add(p.keyPair(keys.ColNarrow, keys.ColWiden), "width")
	add(p.km.Key(keys.ColExpand), "fit")
	if p.locations.query != "" {
		add("esc", "clear filter")
	} else if p.locations.queryLocations != nil || p.locations.queryHosts != nil {
		add("esc", "clear query")
	}
	add(p.km.Key(keys.Query), "AXQL")
	if r.SessionID != "" && !r.remote() {
		add("R", "rename")
	}
	add("s", "sort")
	if r.WindowID != "" && !r.closed && !r.remote() {
		controls := p.locations.selectedControls()
		if controls.Reorder {
			add("M", "reorder "+locationChildLabel(controls))
		} else {
			add("M", "move")
		}
		if controls.Swap {
			add("S", "swap")
		}
	}
	add(p.km.Key(keys.Locations), "hide")
	return createIndex
}

func (p *picker) sessionNormalHints(add func(string, string)) {
	if p.visual >= 0 || len(p.marks) > 0 {
		add(p.km.Key(keys.Yank), "copy IDs")
	}
	add(p.keyPair(keys.Down, keys.Up), "↓/↑")
	add(p.keyPair(keys.ColPrev, keys.ColNext), "←/→")
	add(p.km.Key(keys.Visual), "select")
	add("enter", p.enterHint())
	if p.visual >= 0 || len(p.marks) > 0 {
		add("esc", "clear selection")
	} else if p.committed != 0 {
		add("esc", "clear filter")
	} else if p.hasQueryScope() {
		add("esc", "clear query")
	}
	add(p.km.Key(keys.Filter), "filter")
	add(p.km.Key(keys.Search), "search")
	add(p.km.Key(keys.Query), "AXQL")
	add(p.km.Key(keys.New), "new session")
	if n := p.restoreCount(); n > 0 {
		add(p.km.Key(keys.Restore), fmt.Sprintf("restore %d", n))
	}
	cur, highlighted := p.cur()
	curNonAgent := highlighted && cur.NonAgent
	if p.OnPlace != nil && !curNonAgent && (highlighted || len(p.marks) > 0 || p.visual >= 0) {
		if highlighted && cur.Managed {
			add(p.km.Key(keys.Move), "prefer location")
		} else {
			add(p.km.Key(keys.Move), "move to location")
		}
	}
	add(p.km.Key(keys.GroupBy), "group")
	add(p.km.Key(keys.Scope), "state")
	filterHint := "filters"
	if n := p.activeFiltersCount(); n > 0 {
		filterHint = fmt.Sprintf("filters:%d", n)
	}
	add(p.km.Key(keys.Filters), filterHint)
	if p.locations.scope != "" {
		add(p.km.Key(keys.ToggleClosed), p.locations.closedHint())
	}
	if p.hasNonAgentPanes() || p.hideNonAgentPanes || p.hasCustomPanesConfig() {
		paneHint := "hide panes"
		if p.hasCustomPanesConfig() || (p.resolvePanesPresetID() != pickerview.PanesOn && p.resolvePanesPresetID() != pickerview.PanesOff) {
			paneHint = "panes"
		} else if p.hideNonAgentPanes {
			paneHint = "show panes"
		}
		add(p.km.Key(keys.TogglePanes), paneHint)
	}
	if len(p.locations.browsableMuxes()) > 1 || p.locations.muxFilter != "" {
		add(p.km.Key(keys.MuxFilter), "Client:"+cmp.Or(p.locations.muxFilter, "all"))
	}
	if !curNonAgent {
		add(p.km.Key(keys.ToggleArchived), "archive")
	}
}

func (p *picker) hintBarTail(width int, sessionHints bool) ([]string, string) {
	var endParts []string
	end := ""
	if key := p.km.Key(keys.Help); !p.loading && key != "" {
		endParts = append(endParts, key+" help")
		end = hintKey(key, "help", true)
	}
	if key := p.km.Key(keys.Quit); key != "" && !sessionHints {
		endParts = append(endParts, key+" quit")
		if end != "" {
			end += "  "
		}
		end += hintKey(key, "quit", false)
	}
	if sessionHints {
		// Reserve the tail before fitting the earlier hints, so the column
		// selector stays discoverable even with a wide Locations sidebar.
		for _, item := range []struct {
			action keys.Action
			label  string
		}{{keys.Columns, "columns"}, {keys.Layout, "layout"}} {
			key := p.km.Key(item.action)
			if key == "" {
				continue
			}
			candidate := hintKey(key, item.label, true)
			if end != "" {
				candidate += "  " + end
			}
			if 2+view.Width(candidate) <= width {
				endParts = slices.Insert(endParts, 0, key+" "+item.label)
				end = candidate
			}
		}
	}
	return endParts, end
}

func (p *picker) hintBar(hit int) (string, ev, bool) {
	width := 160
	if p.sc != nil {
		width = p.sc.cols - p.sidebarWidth()
	}
	if p.axqlHintActive() {
		return p.axqlHintBar(hit, width)
	}
	var parts []string
	createIndex := -1
	add := func(key, label string) {
		if key != "" && label != "" {
			parts = append(parts, key+" "+label)
		}
	}
	switch {
	case !p.loading && p.mode != mNormal:
		add("enter", "keep search")
		add("esc", "clear")
		add("↑/↓", "rows")
	case p.locations.focused && p.locations.hasSelection():
		p.locationSelectionHints(add)
	case p.locations.focused:
		createIndex = p.locationNormalHints(add, func() int { return len(parts) })
	case !p.loading:
		p.sessionNormalHints(add)
	}
	sessionHints := !p.loading && !p.locations.focused && p.mode == mNormal
	endParts, end := p.hintBarTail(width, sessionHints)

	var line strings.Builder
	line.Grow(max(width, 0))
	line.WriteString("  ")
	used, available := 2, width-view.Width(end)
	var event ev
	found := false
	for i, part := range parts {
		// Keep the creation action visible even with a long parent name.
		if i == createIndex && available-used > 4 {
			part = "t " + view.Clip(strings.TrimPrefix(part, "t "), available-used-4)
		}
		cells := view.Width(part) + 2
		if used+cells <= available {
			if e, ok := hintEvent(part, hit-used); ok {
				event, found = e, true
			}
			key, label, _ := strings.Cut(part, " ")
			line.WriteString(hintKey(key, label, true))
			line.WriteString("  ")
			used += cells
		}
	}
	for _, part := range endParts {
		if used+view.Width(part) <= width {
			if e, ok := hintEvent(part, hit-used); ok {
				event, found = e, true
			}
		}
		used += view.Width(part) + 2
	}
	return view.Fit(line.String()+end, width), event, found
}

func (p *picker) modeName() string {
	switch {
	case p.loading:
		return "LOADING"
	case p.axql.terminal != nil:
		return strings.ToUpper(p.axql.terminal.name)
	case p.axql.nvim != nil && p.axql.focused:
		return strings.ToUpper(sanitizeAXQLDisplay(p.axql.nvim.grid.currentMode()))
	case p.axql.open && p.axql.focused && p.axql.ed.mode == axqlModeVisual:
		return "VISUAL"
	case p.axql.open && p.axql.focused && p.axql.ed.mode == axqlModeNormal:
		return "NORMAL"
	case p.axql.open && p.axql.focused:
		return "INSERT"
	case p.axqlResultsActive() && !p.locations.focused:
		return "AXQL"
	case p.mode != mNormal:
		return "INSERT"
	case p.visualActive():
		return "VISUAL"
	}
	return "NORMAL"
}

func (p *picker) visualActive() bool {
	if p.locations.focused {
		return p.locations.visualKey != ""
	}
	return p.visual >= 0 && !p.previewFocused
}

// Resolve bindings first: preview line motions extend a visual range, but a
// user who assigned J or K to another action keeps that action.
func (p *picker) keyAction(key string) keys.Action {
	action := p.km.Lookup(key)
	if p.visualActive() {
		switch action {
		case keys.PreviewDown:
			return keys.Down
		case keys.PreviewUp:
			return keys.Up
		}
	}
	return action
}

func (p *picker) handle(e ev) bool {
	if e.t == evHold {
		return false
	}
	if e.t == evResize {
		p.cancelMouse()
		p.sc.acceptResize(e)
		if p.axqlResultsActive() {
			p.syncAXQLPreview()
		}
		return false
	}
	if p.axql.ed.inPaste {
		p.handleAXQLPasteEvent(e)
		return false
	}
	if !p.axql.focused && !p.locations.focused && p.axqlResultsActive() && p.consumeAXQLResultPaste(e) {
		return false
	}
	if p.inNonEditorPaste {
		p.handleNonEditorPasteEvent(e)
		return false
	}
	if e.t == evPasteStart {
		p.cancelMouse()
		if p.axql.open && p.axql.focused {
			p.startAXQLPaste()
		} else {
			p.inNonEditorPaste = true
		}
		return false
	}
	// Until native exit there is no safe snapshot of the editor's unsaved
	// buffer. Keep focus here, including Ctrl-C, Ctrl-O, Ctrl-X and clicks.
	if t := p.axql.terminal; t != nil {
		p.axql.notice = ""
		if e.t == evMouse {
			t.mouse(e.m, p.geometry().editor)
		} else {
			t.key(e)
		}
		return false
	}
	if e.t == evMouse {
		return p.handleMouse(e.m)
	}
	if e.t == evEsc && (p.gesture.target == "move" || p.gesture.target == "list") {
		p.cancelMouse()
		return false
	}
	p.cancelMouse()
	if p.rejection != "" {
		p.rejection = ""
		if e.t == evEsc {
			return false // dismiss only; keep the Session and its filters for retry
		}
	}
	if e.t == evCtrlC && p.axql.nvim != nil && p.axql.focused {
		p.nvimInput(e)
		return false
	}
	if e.t == evCtrlC && (p.axql.focused || p.axqlResultsActive() || (p.axql.open && p.mode == mNormal)) && !p.locations.focused {
		if p.axqlResultsActive() {
			p.dismissAXQLResults()
		} else {
			p.closeAXQLEditor()
		}
		return false
	}
	if p.axql.open && p.axql.focused {
		return p.handleAXQLEditorKey(e)
	}
	if p.axql.open && !p.axqlResultsActive() && !p.locations.focused {
		switch {
		case e.t == evEsc:
			p.closeAXQLEditor()
		case p.km.Lookup(evToKey(e)) == keys.Query:
			p.toggleAXQLMode()
		default:
			p.setAXQLFocus(true)
			return p.handleAXQLEditorKey(e)
		}
		return false
	}
	normal := p.mode == mNormal
	if normal {
		if p.locations.focused {
			return p.handleLocationKey(e)
		}
		if p.axqlResultsActive() {
			return p.handleAXQLResultsKey(e)
		}
		if p.previewFocused && p.handlePreviewKey(e) {
			return false
		}
		if p.awaitingBind {
			return p.handleBindKey(e)
		}
		p.notice, p.flashText = "", ""
	}
	switch e.t {
	case evEnter:
		if normal {
			return p.open()
		}
		if strings.TrimSpace(p.query) != "" {
			p.committed = p.mode
		}
		p.mode = mNormal
		p.recompute()
	case evCtrlC:
		return true
	case evUp:
		p.move(-1)
	case evDown:
		p.move(1)
	case evEsc:
		switch {
		case !normal:
			p.enter(mNormal)
		case p.visual >= 0:
			p.clearVisual()
		case len(p.marks) > 0:
			p.marks = map[string]bool{}
		case p.committed != 0:
			p.enter(mNormal)
		case p.axql.open:
			p.closeAXQLEditor()
		case p.hasQueryScope():
			p.clearQueryScope("")
		case p.locations.hasSidebar():
			p.focusLocations()
		}
		p.previewDirty = true
	default:
		switch {
		case !normal && (e.t == evBack || e.t == evCtrl && e.r == 'h'):
			if p.query != "" {
				p.query = dropLastRune(p.query)
				p.queryChanged()
			}
		case normal || e.t == evCtrl:
			return p.dispatch(p.keyAction(evToKey(e)))
		case e.t == evRune:
			p.query += string(e.r)
			p.queryChanged()
		}
	}
	return false
}

func (p *picker) handlePreviewKey(e ev) bool {
	if key := evToKey(e); key != "" && p.km.Lookup(key) == keys.Query {
		p.toggleAXQLMode()
		return true
	}
	switch {
	case e.t == evUp || e.t == evRune && e.r == 'k':
		p.scrollPreview(-1)
	case e.t == evDown || e.t == evRune && e.r == 'j':
		p.scrollPreview(1)
	case e.t == evLeft || e.t == evRune && e.r == 'h':
		p.previewLeft = max(p.previewLeft-3, 0)
	case e.t == evRight || e.t == evRune && e.r == 'l':
		p.previewLeft = min(p.previewLeft+3, p.previewMaxLeft())
	case e.t == evEsc:
		p.previewFocused = false
	case (e.t == evCtrl || e.t == evRune) && e.r == 'd':
		p.scrollPreview(max(1, p.previewViewH()/2))
	case (e.t == evCtrl || e.t == evRune) && e.r == 'u':
		p.scrollPreview(-max(1, p.previewViewH()/2))
	case e.t == evRune && e.r == 'g':
		p.previewTop, p.previewStick = 0, false
	case e.t == evRune && e.r == 'G':
		p.previewTop, p.previewStick = p.previewMaxTop(), true
	default:
		return false
	}
	return true
}

func (p *picker) canHoldNav() bool {
	return p.sc != nil && p.sc.tsp && !p.loading && p.mode == mNormal && !p.awaitingBind && !p.previewFocused && !(p.axql.open && p.axql.focused) && !p.axql.inFlight && (!p.locations.focused || !p.locations.typing)
}

func (p *picker) stepHoldKey(key rune) bool {
	if !p.canHoldNav() {
		return false
	}
	if p.axqlResultsActive() && !p.locations.focused && (key == 'J' || key == 'K') {
		return false
	}
	action := p.keyAction(string(key))
	switch action {
	case keys.Down, keys.Up:
		if p.locations.focused {
			idx := p.locations.index()
			p.stepLocation(action)
			return p.locations.index() != idx
		}
		if p.axqlResultsActive() {
			g := p.activeGrid()
			prev := g.cursor()
			if action == keys.Down {
				p.gridMove(1)
			} else {
				p.gridMove(-1)
			}
			return g.cursor() != prev
		}
	case keys.PreviewDown, keys.PreviewUp:
		if p.locations.focused {
			return false
		}
		if p.axqlResultsActive() {
			top := p.previewTop
			if action == keys.PreviewDown {
				p.scrollPreview(1)
			} else {
				p.scrollPreview(-1)
			}
			return p.previewTop != top
		}
	default:
		return false
	}
	prev, top := p.cursor, p.previewTop
	p.dispatch(action)
	return p.cursor != prev || p.previewTop != top
}

func (p *picker) handleHoldTick(now time.Time) bool {
	return p.tickHold(now, p.canHoldNav(), p.stepHoldKey)
}

func (p *picker) handleInputBatch(e ev) bool {
	p.batchInput = true
	var startedHold rune
	defer func() {
		p.batchInput = false
		p.flushFilter()
	}()
	for n := 0; n < 4096; n++ {
		if e.t == evHold {
			if e.holdOn && p.canHoldNav() && p.holdKey != e.r {
				p.stopHold()
				startedHold = e.r
			} else if !e.holdOn {
				if e.r == 0 || p.holdKey == e.r {
					p.stopHold()
				}
				if e.r == 0 || startedHold == e.r {
					startedHold = 0
				}
			}
		} else {
			p.stopHold()
			startedHold = 0
			if e.t != evRune && e.t != evBack {
				p.flushFilter()
			}
			if e.t == evEOF {
				return true
			}
			if p.handle(e) {
				return true
			}
			// Stop draining immediately if an async AXQL query launched so
			// subsequent queued keys stay in sc.events for results/typeahead.
			if p.axql.inFlight {
				break
			}
		}
		if n == 63 && !p.axql.ed.inPaste && !p.inNonEditorPaste {
			break
		}
		if (p.axql.ed.inPaste || p.inNonEditorPaste) && n >= 4095 {
			break
		}
		select {
		case next, ok := <-p.sc.events:
			if !ok {
				p.stopHold()
				return true
			}
			e = next
		default:
			goto done
		}
	}
done:
	// A queued release or other input in the same batch cancels the hold
	// before even the first repeat can move the cursor.
	if startedHold != 0 {
		p.startHold(startedHold, time.Now(), p.canHoldNav(), p.stepHoldKey)
	}
	return false
}

func (p *picker) queryChanged() {
	if p.mode == mContent {
		p.armSearch(localSearch)
		p.armSearch(remoteSearch)
		p.recompute()
		return
	}
	p.filterDirty = true
	if !p.batchInput {
		p.flushFilter()
	}
}

func (p *picker) flushFilter() {
	if !p.filterDirty {
		return
	}
	p.filterDirty = false
	p.recomputeFromTop()
}

func (p *picker) recomputeFromTop() {
	p.cursor, p.top = 0, 0
	p.recomputeKeeping(rowRef{})
}

var pickerActions = map[keys.Action]func(*picker){
	keys.Down:            func(p *picker) { p.move(1) },
	keys.Up:              func(p *picker) { p.move(-1) },
	keys.Top:             func(p *picker) { p.move(-p.cursor) },
	keys.Bottom:          func(p *picker) { p.move(len(p.matches)) },
	keys.HalfDown:        func(p *picker) { p.move(p.listHeight() / 2) },
	keys.HalfUp:          func(p *picker) { p.move(-p.listHeight() / 2) },
	keys.PreviewDown:     func(p *picker) { p.scrollPreview(1) },
	keys.PreviewUp:       func(p *picker) { p.scrollPreview(-1) },
	keys.PreviewHalfDown: func(p *picker) { p.scrollPreview(p.previewViewH() / 2) },
	keys.PreviewHalfUp:   func(p *picker) { p.scrollPreview(-p.previewViewH() / 2) },
	keys.PreviewTop:      func(p *picker) { p.previewTop, p.previewStick = 0, false },
	keys.PreviewBottom:   func(p *picker) { p.previewTop, p.previewStick = p.previewMaxTop(), true },
	keys.NextMatch:       func(p *picker) { p.stepMatch(1) },
	keys.PrevMatch:       func(p *picker) { p.stepMatch(-1) },
	keys.ColPrev:         func(p *picker) { p.selectColumn(-1) },
	keys.ColNext:         func(p *picker) { p.selectColumn(1) },
	keys.Sort:            func(p *picker) { p.sortBy(p.selCol) },
	keys.Scope:           (*picker).chooseState,
	keys.Archive:         (*picker).chooseState,
	keys.Fold:            func(p *picker) { p.headerToggle() },
	keys.CollapseAll:     func(p *picker) { p.setCollapsedAll(true) },
	keys.ExpandAll:       func(p *picker) { p.setCollapsedAll(false) },
	keys.FilterColumn:    func(p *picker) { p.enter(mFilter) },
	keys.Search:          func(p *picker) { p.enter(mContent) },
	keys.Locations:       (*picker).toggleLocations,
	keys.FocusLocations:  (*picker).focusLocations,
	keys.GoToTarget:      (*picker).goToTarget,
	keys.FocusSessions:   func(p *picker) { p.previewFocused = false; p.locations.focused = false },
	keys.Layout:          (*picker).toggleLayout,
	keys.ColExpand:       (*picker).toggleColExpand,
	keys.ColNarrow:       func(p *picker) { p.resizeColumn(-colWidthStep) },
	keys.ColWiden:        func(p *picker) { p.resizeColumn(colWidthStep) },
	keys.ResetView:       (*picker).resetView,
	keys.Machines:        (*picker).chooseHost,
	keys.Groups:          func(p *picker) { p.cycleFilter(p.groupNames(), &p.groupFilter) },
	keys.Filter:          (*picker).enterAllFilter,
	keys.JumpOrigin:      (*picker).jumpOrigin,
	keys.Yank:            (*picker).yankSel,
	keys.YankOrigin:      (*picker).yankOrigin,
	keys.Mark:            (*picker).toggleMark,
	keys.Visual:          (*picker).toggleVisual,
	keys.Label:           (*picker).labelEditor,
	keys.Rename:          (*picker).renameRow,
	keys.ToggleArchived:  (*picker).toggleArchived,
	keys.Move:            (*picker).moveSelected,
	keys.OpenWin:         (*picker).reopenWindows,
	keys.ToggleClosed:    (*picker).toggleClosed,
	keys.TogglePanes:     (*picker).toggleNonAgentPanes,
	keys.MuxFilter:       (*picker).chooseMux,
	keys.GroupBy:         (*picker).chooseGroupBy,
	keys.Filters:         (*picker).openPresetMenu,
	keys.Columns:         (*picker).columnEditor,
	keys.Help:            (*picker).showHelp,
	keys.MuxBindings:     (*picker).muxBindings,
	keys.Restore:         (*picker).openRestoreModal,
	keys.Backups:         func(p *picker) { p.openBackupExplorer("") },
	keys.Bind: func(p *picker) {
		if len(p.Config.Binds) > 0 {
			p.awaitingBind = true
		}
	},
}

func (p *picker) dispatch(a keys.Action) bool {
	if p.loading && a != keys.Quit {
		return false
	}
	switch a {
	case keys.OpenArgs, keys.Label, keys.Rename, keys.OpenWin, keys.Bind, keys.Fork, keys.Permissions, keys.Move:
		if slices.ContainsFunc(p.selection(), func(s session.Session) bool { return s.NonAgent }) {
			p.flash("Not an agent Session")
			return false
		}
	}
	switch a {
	case keys.OpenArgs, keys.Permissions, keys.Bind:
		if p.viewOnly(p.selection()) {
			return false
		}
	}
	switch a {
	case keys.OpenArgs, keys.OpenWin, keys.Bind, keys.Fork:
		if slices.ContainsFunc(p.selection(), func(s session.Session) bool { return s.LivePane != "" }) {
			p.notice = "This action requires a saved session"
			return false
		}
	}
	if action := pickerActions[a]; action != nil {
		switch a {
		case keys.Scope, keys.Archive, keys.Machines, keys.GroupBy, keys.MuxFilter, keys.Columns, keys.Label, keys.Move, keys.Restore, keys.Backups:
			p.withSuspendedAXQLEditorModes(func() { action(p) })
		default:
			action(p)
		}
		return false
	}
	switch a {
	case keys.Query:
		p.toggleAXQLMode()
		return false
	case keys.Jump:
		var (
			sess session.Session
			ok   bool
		)
		p.withSuspendedAXQLEditorModes(func() { sess, ok = p.jumpModal() })
		if ok {
			if err := p.OMPViews.CheckSelection(sess, true); err != nil {
				p.notice = err.Error()
				return false
			}
			p.choice = Choice{Picked: []session.Session{sess}}
			return true
		}
	case keys.Open, keys.OpenArgs:
		return p.openWith(a == keys.OpenArgs)
	case keys.Kill:
		return p.killSel()
	case keys.Permissions:
		return p.choosePermissions()
	case keys.Fork:
		sel := p.selection()
		if len(sel) != 1 {
			p.notice = "Select one session to fork"
			return false
		}
		p.choice = Choice{Picked: sel, Fork: true}
		return true
	case keys.New, keys.NewArgs:
		dst, ok := p.newSessionDestination()
		if !ok {
			return false
		}
		choice := Choice{New: a == keys.New, NewArgs: a == keys.NewArgs, NewLocation: dst.Location, NewTarget: dst.action == NewTargetLabel, TargetOwners: p.locations.targetOwners()}
		if dst.closed {
			plan, err := mux.PlanClosedLaunch(p.Inventory, p.locations.records, dst.Location)
			if err != nil {
				p.notice = err.Error()
				return false
			}
			choice.ClosedLaunch, choice.NewLocation = plan, plan.Parent()
		}
		p.choice = choice
		return true
	case keys.Quit:
		return true
	}
	return false
}

func (p *picker) selectColumn(delta int) {
	n := view.NumCols(p.Config)
	p.selCol = (p.selCol + delta + n) % n
	p.revealColumn()
}

func (p *picker) enter(mode int) {
	p.enterWith(mode, p.selCol, view.ColumnKey(p.Config, p.selCol))
}

func (p *picker) enterWith(mode, col int, key string) {
	p.previewFocused = false
	preserve := mode != mNormal && p.mode == mNormal && p.committed == mode && (mode == mContent || p.filterKey == key)
	if !preserve && (p.contentMode() || mode == mContent) {
		p.resetContentSearch()
	}
	p.mode = mode
	if !preserve {
		p.query = ""
	}
	p.committed = 0
	if mode != mContent {
		p.filterCol = col
		p.filterKey = key
	}
	p.recompute()
}

func (p *picker) enterAllFilter() {
	p.enterWith(mFilter, -1, filterAllKey)
}

func (p *picker) move(d int) {
	if len(p.matches) == 0 {
		return
	}
	p.cursor = clamp(p.cursor+d, 0, len(p.matches)-1)
	p.fixScroll()
	p.markPreviewDirty()
}

func (p *picker) fixScroll() {
	p.fixScrollFor(p.listHeight())
}

func (p *picker) fixScrollFor(height int) {
	p.top = scrollTop(p.cursor, min(p.top, len(p.matches)-height), height)
}

func (p *picker) clampCursor() {
	p.cursor = max(0, min(p.cursor, len(p.matches)-1))
}

func (p *picker) toggleColExpand() {
	key := view.ColumnKey(p.Config, p.selCol)
	if key == "" {
		return
	}
	if p.expandedCols == nil {
		p.expandedCols = map[string]bool{}
	}
	toggleKey(p.expandedCols, key)

	p.Config.ColWidths = nil
	p.applySavedColLayout()
	p.applyExpandedCols()
	p.previewDirty = true
}

func (p *picker) applyExpandedCols() {
	if len(p.expandedCols) == 0 {
		return
	}
	if p.Config.ColWidths == nil {
		p.Config.ColWidths = map[string]int{}
	}
	for key := range p.expandedCols {
		idx := view.ColumnIndex(p.Config, key)
		if idx < 0 {
			continue
		}
		w := view.Width(view.ColumnLabel(p.Config, idx)) + 1
		for _, s := range p.Sessions {
			w = max(w, view.ColumnNaturalWidth(p.Config, p.Models, s, p.Meta[session.Key(s)], idx))
		}

		if p.sc != nil && p.sc.cols > 40 && w > p.sc.cols*2/3 {
			w = p.sc.cols * 2 / 3
		}
		p.Config.ColWidths[key] = w
	}
}

func (p *picker) sortBy(col int) {
	ref := p.cursorRef()
	if p.sortCol == col {
		p.sortDesc = !p.sortDesc
	} else {
		p.sortCol = col
		p.sortDesc = view.DefaultDescFor(p.Config, col)
	}
	p.sortTouched = true
	p.saveCurrentPrefs()
	p.applySort()
	p.recomputeKeeping(ref)
}

func toggleKey(set map[string]bool, key string) {
	if set[key] {
		delete(set, key)
	} else {
		set[key] = true
	}
}

func (p *picker) toggleMark() {
	if s, ok := p.cur(); ok {
		toggleKey(p.marks, session.Key(s))
		p.move(1)
	}
}

func (p *picker) toggleVisual() {
	if p.visual < 0 {
		if g, ok := p.rowHeader(p.cursor); ok {
			p.toggleGroupMarks(g)
			return
		}
		if s, ok := p.cur(); ok {
			p.visual, p.visualKey = p.cursor, session.Key(s)
		}
		return
	}
	for _, s := range p.visualSessions() {
		p.marks[session.Key(s)] = true
	}
	p.clearVisual()
}

func (p *picker) clearVisual() { p.visual, p.visualKey = -1, "" }

func (p *picker) toggleGroupMarks(g groupRow) {
	all := !slices.ContainsFunc(g.members, func(i int) bool { return !p.marks[session.Key(p.Sessions[i])] })
	for _, i := range g.members {
		if all {
			delete(p.marks, session.Key(p.Sessions[i]))
		} else {
			p.marks[session.Key(p.Sessions[i])] = true
		}
	}
}

func (p *picker) matchIndexOf(key string) int {
	return p.matchRefIndex(rowRef{sessionKey: key})
}

func (p *picker) matchRefIndex(ref rowRef) int {
	if ref.valid() {
		for mi := range p.matches {
			if p.refAt(mi) == ref {
				return mi
			}
		}
	}
	return -1
}

func (p *picker) restoreCursorRef(ref rowRef) bool {
	if mi := p.matchRefIndex(ref); mi >= 0 {
		p.cursor = mi
		return true
	}
	return false
}

func (p *picker) visualSessions() []session.Session {
	if p.visual < 0 {
		return nil
	}
	lo, hi := min(p.visual, p.cursor), max(p.visual, p.cursor)
	var out []session.Session
	for mi := lo; mi <= hi; mi++ {
		if s, ok := p.rowSession(mi); ok {
			out = append(out, s)
		}
	}
	return out
}

func (p *picker) inVisual(mi int) bool {
	if p.visual < 0 {
		return false
	}
	lo, hi := min(p.visual, p.cursor), max(p.visual, p.cursor)
	return mi >= lo && mi <= hi
}

func (p *picker) selection() []session.Session {
	seen := map[string]bool{}
	var picked []session.Session
	for _, s := range p.Sessions {
		if p.marks[session.Key(s)] {
			seen[session.Key(s)] = true
			picked = append(picked, s)
		}
	}
	for _, s := range p.visualSessions() {
		if !seen[session.Key(s)] {
			seen[session.Key(s)] = true
			picked = append(picked, s)
		}
	}
	if len(picked) == 0 {
		if s, ok := p.cur(); ok {
			picked = []session.Session{s}
		}
	}
	return picked
}

func (p *picker) labelEditor() {
	picked := p.selection()
	sel := slices.DeleteFunc(slices.Clone(picked), func(s session.Session) bool { return s.Host != "" })
	if len(sel) == 0 {
		if len(picked) > 0 {
			p.notice = "Labels can only be edited on local Sessions"
		}
		return
	}
	menu := &menuState{controls: []menuControl{
		{"a add", ev{t: evRune, r: 'a'}}, {"e edit", ev{t: evRune, r: 'e'}},
		{"d delete", ev{t: evRune, r: 'd'}}, {"p project", ev{t: evRune, r: 'p'}},
		{"Esc done", ev{t: evEsc}},
	}}
	for {
		items := p.labelUnion(sel)
		menu.viewport(len(items), max(1, p.sc.rows-7))
		p.sc.render(p.overlay(p.labelBox(items, menu, len(sel))))
		e, handled := menu.next(p.sc, len(items), true, ev{t: evEnter})
		if handled {
			continue
		}
		switch e.t {
		case evEsc, evCtrlC:
			return
		case evEnter:
			if len(items) > 0 {
				p.editLabel(sel, items[menu.cursor].label)
			}
		case evRune:
			switch e.r {
			case 'q':
				return
			case 'p':
				p.editProject(sel, items)
			case 'a', 'n':
				if edit := strings.TrimSpace(p.promptText("add ❯ ", "key=value or a bare flag · Enter applies to the selection", "")); edit != "" {
					p.applyLabelEdit(sel, edit)
				}
			case 'e':
				if len(items) > 0 {
					p.editLabel(sel, items[menu.cursor].label)
				}
			case 'd', 'x':
				if len(items) > 0 {
					p.applyLabelEdit(sel, "-"+labelKeyOf(items[menu.cursor].label))
				}
			}
		}
	}
}

func (p *picker) renameRow() {
	s, ok := p.cur()
	if !ok {
		return
	}
	if s.NonAgent {
		p.flash("Not an agent Session")
		return
	}
	if s.Host != "" && p.RemoteRename == nil {
		p.notice = "Cannot rename Sessions on " + s.Host
		return
	}
	if p.renames[session.Key(s)].pending != "" {
		return
	}
	raw, accepted := p.sc.editText(s.Name, func(text string) []string {
		return p.overlay(p.sc.textBox("rename ❯ ", "renaming "+session.Key(s)+" · Enter applies", text))
	})
	if !accepted {
		return
	}
	name := strings.TrimSpace(raw)
	if name == "" || name == s.Name {
		return
	}
	if s.Host != "" {
		p.startRemoteRename(s, name)
		return
	}
	p.applyRename(s, name)
}

func (p *picker) applyRename(s session.Session, name string) {
	p.editMetadata([]session.Session{s}, service.MetaPatch{Name: &name})
}

type labelItem struct {
	label string
	n     int
}

func (p *picker) labelUnion(sel []session.Session) []labelItem {
	byID := map[string]bool{}
	for _, s := range sel {
		if s.Host == "" {
			byID[s.ID] = true
		}
	}
	indices := map[string]int{}
	items := []labelItem{}
	for _, s := range p.Sessions {
		if s.Host != "" || !byID[s.ID] {
			continue
		}
		for _, label := range s.Labels {
			if _, ok := indices[label]; !ok {
				indices[label] = len(items)
				items = append(items, labelItem{label: label})
			}
			items[indices[label]].n++
		}
	}
	return items
}

func (p *picker) editLabel(sel []session.Session, old string) {
	edit := strings.TrimSpace(p.promptText("edit ❯ ", "editing "+old+" · Enter applies to the selection", old))
	if edit == "" || edit == old {
		return
	}
	p.applyLabelEdit(sel, "-"+labelKeyOf(old), edit)
}

func labelKeyOf(l string) string {
	key, _, _ := strings.Cut(l, "=")
	return key
}

func (p *picker) applyLabelEdit(sel []session.Session, edits ...string) {
	// Preserve edit order: replacing a label removes the old key first.
	p.editMetadata(sel, service.MetaPatch{AddLabels: edits})
}

func (p *picker) refreshRows(ref rowRef) {
	p.rowText = nil
	p.applySort()
	if p.locations.presetFilterActive || p.locations.presetGroupActive {
		p.locations.rebuild()
	}
	p.recomputeKeeping(ref)
}

func (p *picker) editMetadata(sel []session.Session, patch service.MetaPatch) {
	ref := p.cursorRef()
	c := service.Catalog{Sessions: p.Sessions, Inventory: p.Inventory}
	changed, err := c.EditSelectedMeta(p.Config, p.mx, sel, patch)
	if err != nil {
		p.notice = err.Error()
	}
	if !changed {
		return
	}
	p.locations.revision++
	p.syncLogicalLocations(p.Sessions, false)
	p.locations.rebuild()
	p.refreshRows(ref)
}

func (p *picker) toggleArchived() { p.removeSessions(false) }

// Render before a potentially slow stop or peer metadata write. A dismissal
// changes only visibility; never use it as evidence that a process stopped.
func (p *picker) paintRemoval() {
	if p.sc != nil && p.sc.out != nil {
		p.sc.render(p.frameLines())
	}
}

func (p *picker) removeSessions(stop bool) {
	sel := p.selection()
	if len(sel) == 0 {
		return
	}
	var running []session.Session
	changes := make([]ArchiveChange, 0, len(sel))
	marked := 0
	for _, s := range sel {
		if p.marks[session.Key(s)] {
			marked++
		}
		if s.NonAgent {
			continue
		}
		if stop && p.OnKill != nil && p.Meta[session.Key(s)].State == state.Live && s.LivePane == "" && !p.OMPViews.ViewOnly(s) {
			running = append(running, s)
		}
		if p.OnArchive != nil && (!stop || !s.Archived) {
			changes = append(changes, ArchiveChange{Session: s, Archived: !s.Archived})
		}
	}
	// A refresh can remove marked rows. Never act on the fallback cursor
	// or just the surviving subset of an explicit selection.
	if marked != len(p.marks) {
		p.notice = "Sessions changed; clear the selection and try again"
		return
	}
	if stop {
		msg := fmt.Sprintf("Hide %d selected row%s?", len(sel), plural(len(sel)))
		if len(changes) > 0 {
			msg = fmt.Sprintf("Archive %d Session%s and hide selection?", len(changes), plural(len(changes)))
		}
		if len(running) > 0 {
			msg = fmt.Sprintf("Stop %d live Session%s for everyone, archive and hide selection?", len(running), plural(len(running)))
		}
		if !p.askConfirm(msg) {
			return
		}
	}

	if p.dismissed == nil {
		p.dismissed = make(map[dismissedSession]bool)
	}
	for _, s := range sel {
		p.dismissed[p.dismissal(&s)] = true
	}
	clear(p.marks)
	p.clearVisual()
	p.recompute()
	p.settleCursorAfterArchive()
	p.paintRemoval()

	p.notice = "Hidden in this picker; Ctrl-R restores"
	if len(changes) != 0 {
		errs := p.OnArchive(changes)
		result := p.applyArchiveBatch(changes, errs, time.Now())
		p.notice = archiveNotice(result.archived, result.unarchived, result.failed, result.firstErr)
		if result.failed != 0 {
			p.notice = "Hidden here; " + p.notice
		}
		p.refreshRows(p.cursorRef())
		p.settleCursorAfterArchive()
	}
	if len(running) != 0 {
		if err := p.OnKill(running); err != nil {
			p.reportError("Hidden here; stop unconfirmed: ", err)
		} else {
			p.notice = fmt.Sprintf("Stopped %d Session%s · %s", len(running), plural(len(running)), p.notice)
		}
		p.kickReindex()
	}
}

func (p *picker) settleCursorAfterArchive() {
	// recomputeKeeping has already restored or clamped the cursor.
	if _, ok := p.cur(); ok || len(p.matches) == 0 {
		return
	}
	for _, step := range []int{1, -1} {
		for mi := p.cursor; mi >= 0 && mi < len(p.matches); mi += step {
			if _, ok := p.rowSession(mi); ok {
				p.cursor = mi
				p.fixScroll()
				return
			}
		}
	}
}

func (p *picker) applyArchiveBatch(changes []ArchiveChange, errs map[string]error, now time.Time) archiveBatchResult {
	var result archiveBatchResult
	byKey := make(map[string]int, len(p.Sessions))
	for i := range p.Sessions {
		byKey[session.Key(p.Sessions[i])] = i
	}
	if p.archiveEdits == nil {
		p.archiveEdits = map[string]archiveEdit{}
	}
	for _, ch := range changes {
		key := session.Key(ch.Session)
		if err := errs[key]; err != nil {
			result.failed++
			if result.firstErr == nil {
				result.firstErr = err
			}
			continue
		}
		edit := archiveEdit{archived: ch.Archived, owner: ch.Session.ArchiveOwner}
		if ch.Archived {
			edit.archivedAt = now
			result.archived++
		} else {
			result.unarchived++
		}
		p.archiveEdits[key] = edit
		if p.archive != retention.All {
			// The archive filter now hides the row. A later unarchive must
			// reveal it without requiring a picker restart.
			delete(p.dismissed, p.dismissal(&ch.Session))
		}
		if i, ok := byKey[key]; ok {
			p.Sessions[i].Archived, p.Sessions[i].ArchivedAt = edit.archived, edit.archivedAt
		}
		if p.Meta != nil {
			m := p.Meta[key]
			m.Archived = ch.Archived
			p.Meta[key] = m
		}
	}
	return result
}

func archiveNotice(archived, unarchived, failed int, firstErr error) string {
	var parts []string
	if archived > 0 {
		parts = append(parts, "archived "+strconv.Itoa(archived)+" session"+plural(archived))
	}
	if unarchived > 0 {
		parts = append(parts, "unarchived "+strconv.Itoa(unarchived)+" session"+plural(unarchived))
	}
	if len(parts) == 0 {
		parts = append(parts, "no archive changes")
	}
	msg := view.ANSI("1;36", strings.Join(parts, "  ·  "))
	if failed > 0 {
		fail := "failed " + strconv.Itoa(failed)
		if failed == 1 && firstErr != nil {
			fail += ": " + firstErr.Error()
		}
		msg += view.ANSI("1;33", "  ·  "+fail)
	}
	return msg
}

func (p *picker) labelBox(items []labelItem, menu *menuState, nSel int) []string {
	inner := 50
	for _, it := range items {
		if w := view.Width(it.label) + 8; w > inner {
			inner = w
		}
	}
	if m := p.sc.cols - 6; m > 0 && inner > m {
		inner = m
	}
	title := fmt.Sprintf("labels · %d selected", nSel)
	var rows []string
	if len(items) == 0 {
		rows = append(rows, view.ANSI("2", "(no labels)"))
	}
	for i := menu.top; i < min(menu.top+max(1, p.sc.rows-7), len(items)); i++ {
		it := items[i]
		cover := fmt.Sprintf("%d/%d", it.n, nSel)
		line := view.Pad(view.Clip(it.label, inner-len(cover)-1), inner-len(cover)-1) + " " + view.ANSI("2", cover)
		if i == menu.cursor {
			line = "\x1b[7m" + view.Pad(view.StripANSI(line), inner) + "\x1b[0m"
		}
		rows = append(rows, line)
	}
	return menu.box(p.sc, inner, []string{view.ANSI("1;36", title)}, rows)
}

const moveUnsupported = "This Client cannot move Sessions"

func (p *picker) viewOnly(picked []session.Session) bool {
	for _, s := range picked {
		if p.OMPViews.ViewOnly(s) {
			p.notice = "Cannot change a Session identified only by its journal"
			return true
		}
	}
	return false
}

const noAttachedTarget = "No shared attached Location. Run 'ax attach ID' in the desired Location first"

// A managed batch can only prefer an attached Location shared by all selected runs.
// Refresh attachment evidence without replacing the original run pins.
func (p *picker) managedMoveTargets(picked []session.Session) (map[string]int, string) {
	if !slices.ContainsFunc(picked, func(s session.Session) bool { return s.Managed }) {
		return nil, ""
	}
	targets := make(map[string]int)
	for i, s := range picked {
		if !s.Managed {
			return nil, "Select managed Sessions separately to set a preferred Location"
		}
		if s.Host != "" {
			return nil, "Managed peer Sessions cannot move to local Locations"
		}
		j := slices.IndexFunc(p.Sessions, func(row session.Session) bool {
			return row.Host == "" && row.ID == s.ID && row.Harness == s.Harness && row.Managed && row.ManagedRunID == s.ManagedRunID
		})
		if j < 0 || s.ManagedRunID == "" || p.Sessions[j].ManagedRun == nil || p.Sessions[j].ManagedRun.RunID != s.ManagedRunID {
			return nil, "Managed Session changed; select it again"
		}
		for loc := range p.Inventory.ManagedMoveTargets(p.Sessions[j].ManagedRun) {
			if key := loc.Key(); targets[key] == i {
				targets[key]++
			}
		}
	}
	return targets, ""
}

func (p *picker) moveSelected() {
	picked := p.selection()
	if p.OnPlace == nil {
		p.notice = moveUnsupported
		if slices.ContainsFunc(picked, func(s session.Session) bool { return s.Managed }) {
			p.notice = noAttachedTarget
		}
		return
	}
	if slices.ContainsFunc(picked, func(s session.Session) bool { return s.NonAgent }) {
		p.flash("Not an agent Session")
		return
	}
	if len(picked) == 0 || p.viewOnly(picked) {
		return
	}
	if !p.refreshLocations() {
		if p.InventoryErr == nil && slices.ContainsFunc(picked, func(s session.Session) bool { return s.Managed }) {
			p.flash(noAttachedTarget)
		}
		return
	}
	targets, problem := p.managedMoveTargets(picked)
	if problem != "" {
		p.flash(problem)
		return
	}
	var choices []locationRow
	for _, r := range p.locations.rows {
		if !r.moveDestination() {
			continue
		}
		if targets != nil {
			if !r.IsTarget() || targets[r.Key()] != len(picked) {
				continue
			}
			r.action = r.path()
			if owner := locationOwner(r.Location); owner != "" {
				r.action = owner + " · " + r.action
			}
		}
		choices = append(choices, r)
	}
	title := "Move to Location"
	if targets != nil {
		if len(choices) == 0 {
			p.flash(noAttachedTarget)
			return
		}
		title = "Prefer Location"
	}
	dest, ok := p.chooseLocationFrom(title, choices, targets == nil)
	if !ok {
		return
	}
	if dest.SessionID == "" {
		dest.Instance = p.locations.draftInstance()
		controls := p.locations.selectedControls()
		if dest.Session == "" {
			dest.Session = strings.TrimSpace(p.promptText("❯ ", "New "+controls.ParentName+" name", ""))
			if dest.Session == "" {
				return
			}
		}
	}
	p.placeSessions(picked, dest.Location)
}

func (p *picker) placeSessions(picked []session.Session, dest mux.Location) {
	if p.viewOnly(picked) {
		return
	}
	loc, failed := p.OnPlace(p.Config, picked, p.Sessions, dest)
	p.clearVisual()
	p.marks = map[string]bool{}
	if loc.SessionID != "" && len(failed) == 0 {
		p.selectCreatedLocation(loc)
	} else {
		p.refreshLocations()
	}
	var message strings.Builder
	for _, s := range picked {
		key := session.Key(s)
		if err := failed[key]; err != nil {
			p.marks[key] = true
			if message.Len() > 0 {
				message.WriteString("\n\n")
			}
			fmt.Fprintf(&message, "%s\nSession: %s", err, key)
		}
	}
	if message.Len() > 0 {
		title := "Move failed"
		if len(picked) > 1 {
			title = fmt.Sprintf("Move failed for %d of %d Sessions", len(p.marks), len(picked))
		}
		p.showActionError(title, message.String(), false)
	} else if picked[0].Managed {
		p.flash("Preferred Location: " + loc.DisplayPath())
	} else {
		p.flash(fmt.Sprintf("Moved %d to %s", len(picked), locationRow{Location: loc}.path()))
	}
	p.recompute()
}

func (p *picker) reopenWindows() {
	if p.OnOpenWindows == nil {
		return
	}
	sel := p.selection()
	if len(sel) == 0 || p.viewOnly(sel) {
		return
	}
	locations, ok := p.resumeLocations(sel, false)
	if !ok {
		return
	}
	opened, err := p.OnOpenWindows(p.Config, sel, p.Sessions, locations)
	p.notice = view.ANSI("1;36", "opened "+strconv.Itoa(opened)+" location"+plural(opened))
	p.reportError(p.notice+"; ", err)
	p.finishSelectionAction()
}

func (p *picker) open() bool { return p.openWith(false) }

func (p *picker) openWith(withArgs bool) bool {
	if p.headerToggle() {
		return false
	}
	if p.visual >= 0 {
		p.toggleVisual()
		return false
	}
	picked := p.selection()
	if len(picked) == 0 {
		return false
	}
	ok, msg := p.openPickedSessions(picked, withArgs)
	if !ok && msg != "" {
		p.notice = msg
	}
	return ok
}

func (p *picker) openPickedSessions(picked []session.Session, withArgs bool) (bool, string) {
	if len(picked) == 0 {
		return false, ""
	}
	for _, row := range picked {
		if err := p.OMPViews.CheckSelection(row, !withArgs && len(picked) == 1); err != nil {
			return false, err.Error()
		}
	}
	if slices.ContainsFunc(picked, func(s session.Session) bool { return s.NonAgent }) {
		if withArgs {
			p.flash("Not an agent Session")
			return false, ""
		}
		if len(picked) != 1 {
			p.flash("Select one non-agent pane to focus")
			return false, ""
		}
		p.choice = Choice{Picked: picked}
		return true, ""
	}
	prevNotice := p.notice
	locations, ok := p.resumeLocations(picked, true)
	if !ok {
		if p.notice != prevNotice {
			return false, p.notice
		}
		return false, ""
	}
	p.choice = Choice{Picked: picked, WithArgs: withArgs, ResumeLocations: locations}
	return true, ""
}

func (p *picker) killSel() bool {
	p.removeSessions(true)
	return false
}

// Consume queued action keys here, not on the selection behind the dialog.
func (p *picker) showActionError(heading, message string, canQuit bool) bool {
	menu := menuState{controls: []menuControl{{"Esc back", ev{t: evEsc}}}}
	if canQuit {
		menu.controls = append(menu.controls, menuControl{"q close picker", ev{t: evRune, r: 'q'}})
	}
	message = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) && r != '\n' {
			return ' '
		}
		return r
	}, view.StripANSI(message))
	var lines []string
	width, top := 0, 0
	for {
		if w := clamp(p.sc.cols-6, 1, 76); w != width {
			width = w
			lines = strings.Split(ansi.Wrap(message, width, ""), "\n")
		}
		height := max(1, p.sc.rows-6)
		top = clamp(top, 0, max(0, len(lines)-height))
		title := heading
		if len(lines) > height {
			title += " · ↑/↓ scroll"
		}
		box := menu.box(p.sc, width, []string{view.ANSI("1;33", view.Clip(title, width))}, lines[top:min(top+height, len(lines))])
		p.sc.render(p.overlay(box))
		e, handled := menu.next(p.sc, 0, false, ev{})
		if handled {
			continue
		}
		switch e.t {
		case evUp:
			top--
		case evDown:
			top++
		case evEsc, evCtrlC:
			return false
		case evRune:
			if canQuit && e.r == 'q' {
				return true
			}
		}
	}
}

func (p *picker) confirm(msg string) bool {
	yes := false
	menu := &menuState{}
	inPaste := false
	for {
		if !inPaste {
			p.sc.render(p.overlay(p.confirmBox(msg, yes, menu)))
		}
		if inPaste {
			e, ok := <-p.sc.events
			if !ok || e.t == evEOF || e.t == evCtrlC {
				return false
			}
			if p.sc.acceptResize(e) {
				continue
			}
			if e.t == evPasteEnd {
				inPaste = false
			}
			// Ignore all pasted keys/newlines so pasting cannot confirm.
			continue
		}
		e, handled := menu.next(p.sc, 0, false, ev{})
		if handled {
			continue
		}
		switch {
		case e.t == evPasteStart:
			inPaste = true
		case e.t == evEnter:
			return yes
		case e.t == evEsc || e.t == evCtrlC || e.t == evRune && strings.ContainsRune("nNq", e.r):
			return false
		case e.t == evRune && (e.r == 'y' || e.r == 'Y'):
			return true
		case e.t == evLeft || e.t == evRight || e.t == evUp || e.t == evDown || e.t == evRune && strings.ContainsRune("hljkHL", e.r):
			yes = !yes
		}
	}
}

func (p *picker) overlay(box []string) []string {
	return composite(p.frameLines(), box, p.sc.rows, p.sc.cols)
}

func composite(base, box []string, rows, cols int) []string {
	if len(box) == 0 {
		return base
	}
	area := centeredBox(box, rows, cols)
	x, y, boxW := area.x, area.y, area.w
	for i, ln := range box {
		r := y + i
		for r >= len(base) {
			base = append(base, "")
		}
		row := base[r]
		left := view.Pad(view.Fit(row, x), x)
		right := ansiSkip(row, x+boxW)
		base[r] = left + view.Pad(ln, boxW) + "\x1b[0m" + right
	}
	return base
}

func centeredBox(box []string, rows, cols int) paneRect {
	width := 0
	for _, line := range box {
		width = max(width, view.Width(line))
	}
	return paneRect{max((cols-width)/2, 0), max((rows-len(box))/2, 0), width, len(box)}
}

func ansiSkip(s string, n int) string { return view.CellWindow(s, n, view.Width(s)) }

func (p *picker) confirmBox(msg string, yes bool, menu *menuState) []string {
	no, ye := "  no  ", "  yes  "
	if yes {
		ye = "\x1b[7m" + ye + "\x1b[0m"
	} else {
		no = "\x1b[7m" + no + "\x1b[0m"
	}
	menu.controls = []menuControl{{no, ev{t: evRune, r: 'n'}}, {ye, ev{t: evRune, r: 'y'}}}
	inner := max(view.Width(msg), 24)
	if p.sc != nil && p.sc.cols > 6 {
		inner = min(inner, p.sc.cols-6)
	}
	return menu.box(p.sc, inner, []string{view.ANSI("1;37", view.Clip(msg, inner))}, nil)
}

// A results paste is never typeahead. Its boundaries can straddle cancellation,
// a drain and the next input batch; even pasted control keys are just data.
func (p *picker) consumeAXQLResultPaste(e ev) bool {
	if !p.inNonEditorPaste && e.t != evPasteStart {
		return false
	}
	if e.t == evPasteStart {
		p.cancelMouse()
	}
	p.inNonEditorPaste = e.t != evPasteEnd
	return true
}

func (p *picker) handleNonEditorPasteEvent(e ev) {
	switch e.t {
	case evPasteEnd, evCtrlC:
		p.inNonEditorPaste = false
	case evRune:
		if isUnsafeTerminalRune(e.r) {
			return
		}
		switch {
		case p.locations.focused && p.locations.typing:
			p.locations.query += string(e.r)
			p.locations.filterRows()
			p.recompute()
		case !p.locations.focused && !p.axqlResultsActive() && p.mode != mNormal:
			p.query += string(e.r)
			p.queryChanged()
		}
	}
}

func (p *picker) showHelp() {
	top := 0
	query := ""
	searching := false
	inPaste := false
	menu := &menuState{}
	for {
		lines := strings.Split(view.HelpFiltered(p.km, p.sc.rows, p.sc.cols, query), "\n")
		height := max(p.sc.rows-1, 1)
		top = clamp(top, 0, max(len(lines)-height, 0))
		frame := make([]string, height+1)
		copy(frame, lines[top:min(top+height, len(lines))])
		switch {
		case searching:
			menu.hints = []menuControl{{"enter keep", ev{t: evEnter}}, {"esc done", ev{t: evEsc}}}
			frame[height] = view.Fit("  "+view.ANSI("1;36", "/ ")+query+"\x1b[7m \x1b[0m  "+hintKey("enter", "keep", true)+"  "+hintKey("esc", "done", true)+"  "+hintKey("ctrl-u", "clear", true), p.sc.cols)
		case query != "":
			menu.hints = []menuControl{{"/ edit", ev{t: evRune, r: '/'}}, {"↑", ev{t: evUp}}, {"↓", ev{t: evDown}}, {"esc clear", ev{t: evEsc}}, {"q close", ev{t: evRune, r: 'q'}}}
			frame[height] = view.Fit("  "+view.ANSI("36", "/"+query)+"  "+hintKey("/", "edit", true)+"  "+hintKey("↑/↓", "scroll", true)+"  "+hintKey("esc", "clear", true)+"  "+hintKey("q", "close", true), p.sc.cols)
		default:
			menu.hints = []menuControl{{"/ search", ev{t: evRune, r: '/'}}, {"↑", ev{t: evUp}}, {"↓", ev{t: evDown}}, {"scroll", ev{t: evDown}}, {"esc close", ev{t: evEsc}}}
			frame[height] = view.Fit("  "+hintKey("/", "search", true)+"  "+hintKey("↑/↓", "scroll", true)+"  "+hintKey("esc", "close", true), p.sc.cols)
		}
		menu.hintLine, menu.hintArea = frame[height], paneRect{0, height, p.sc.cols, 1}
		if !inPaste {
			p.sc.render(frame)
		}
		e, ok := <-p.sc.events
		if !ok || e.t == evEOF {
			return
		}
		if e.t == evHold {
			continue
		}
		if p.sc.acceptResize(e) {
			menu.held = false
			continue
		}
		if inPaste {
			switch e.t {
			case evCtrlC:
				return
			case evPasteEnd:
				inPaste = false
			case evRune:
				if searching && !isUnsafeTerminalRune(e.r) {
					query, top = query+string(e.r), 0
				}
			}
			continue
		}
		if e.t == evPasteStart {
			inPaste = true
			continue
		}
		if e.t == evMouse && (menu.held || menu.hintArea.contains(e.m.x, e.m.y)) {
			var handled bool
			e, handled = menu.input(e, 0, false, ev{})
			if handled {
				continue
			}
		} else if e.t != evMouse {
			menu.held = false
		}
		if e.t == evMouse && e.m.action == mouseWheel && e.m.button < 2 {
			top += 6*e.m.button - 3
			continue
		}
		if searching {
			switch {
			case e.t == evCtrlC:
				return
			case e.t == evEsc || e.t == evEnter:
				searching = false
			case e.t == evBack || (e.t == evCtrl && e.r == 'h'):
				query, top = dropLastRune(query), 0
			case e.t == evCtrl && e.r == 'u':
				query, top = "", 0
			case e.t == evRune:
				query, top = query+string(e.r), 0
			case e.t == evDown:
				top++
			case e.t == evUp:
				top--
			}
			continue
		}
		switch {
		case e.t == evRune && (e.r == '/' || e.r == 'i'):
			searching = true
		case e.t == evDown || e.t == evRune && e.r == 'j':
			top++
		case e.t == evUp || e.t == evRune && e.r == 'k':
			top--
		case e.t == evCtrl && e.r == 'd':
			top += height / 2
		case e.t == evCtrl && e.r == 'u':
			top -= height / 2
		case e.t == evRune && e.r == 'g':
			top = 0
		case e.t == evRune && e.r == 'G':
			top = len(lines)
		case e.t == evEsc:
			if query != "" {
				query, top = "", 0
			} else {
				return
			}
		case e.t == evMouse:
			if e.m.action == mouseUp && e.m.button == 0 {
				return
			}
		default:
			return
		}
	}
}

func (p *picker) cycleFilter(names []string, current *string) {
	if len(names) == 0 {
		return
	}
	exitingAXQL := p.axqlFilter.active
	if exitingAXQL {
		p.exitAXQLFilterPreserving("group")
	}
	*current = cycleNext(names, *current)
	p.recompute()
	if exitingAXQL {
		p.pruneInvisibleMarks()
	}
}

func cycleNext(names []string, cur string) string {
	if next := slices.Index(names, cur) + 1; next < len(names) {
		return names[next]
	}
	return ""
}

func (p *picker) machineNames() []string {
	var names []string
	for _, h := range p.Hosts {
		names = append(names, h.Name)
	}
	return names
}

func dropLastRune(s string) string {
	if s == "" {
		return s
	}
	_, sz := utf8.DecodeLastRuneInString(s)
	return s[:len(s)-sz]
}

func clamp(n, lo, hi int) int {
	return max(lo, min(n, hi))
}

func (p *picker) askConfirm(msg string) bool {
	if p.confirmFn != nil {
		return p.confirmFn(msg)
	}
	return p.confirm(msg)
}

func (p *picker) finishSelectionAction() {
	p.marks = map[string]bool{}
	p.clearVisual()
	p.kickReindex()
	p.recompute()
}

func (p *picker) reportError(prefix string, err error) {
	if err == nil {
		return
	}
	message := prefix + strings.ReplaceAll(err.Error(), "\n", "; ")
	if _, rejected := err.(SelectionError); rejected {
		p.rejection = message
	} else {
		p.notice = message
	}
}
