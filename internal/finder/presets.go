package finder

import (
	"cmp"
	"context"
	"encoding/binary"
	"fmt"
	"hash/fnv"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/agentswitch-org/ax/internal/axql"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/keys"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/pickerview"
	"github.com/agentswitch-org/ax/internal/retention"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/uistate"
	"github.com/agentswitch-org/ax/internal/view"
)

const presetClockRefreshInterval = 3 * time.Second

type presetState struct {
	reg       *pickerview.Registry
	regReady  bool
	regErr    string
	hasConfig bool
	nowFn     func() time.Time // nil in production; overridden only in deterministic tests

	// Active Sessions table preset selections.
	sessionStateID    string
	syncedScope       scopeMode
	syncedArchive     retention.ArchiveFilter
	sessionFilterIDs  []string
	panesPresetID     string
	syncedHidePanes   bool
	customDefaultInit bool
	revealUnfiltered  bool

	// Active Location tree preset selections.
	locStateID   string
	locFilterIDs []string

	// Cached immutable in-memory LiveSnapshot (never built on redraw).
	snapFP     uint64
	snapHost   string
	snapMux    string
	snap       *pickerview.LiveSnapshot
	snapBuilds int

	// Cached compiled plans (recompiled only when active controls change).
	sessPlanKey      string
	sessPlan         *pickerview.CompiledPlan
	panesPlanKey     string
	panesPlan        *pickerview.CompiledPlan
	panesPlanGrouped bool
	locPlanKey       string
	locPlan          *pickerview.CompiledPlan

	// Latest evaluation outputs (read-only during redraw).
	sessGroupByKey   map[string]pickerview.GroupTuple
	panesGroupByKey  map[string]pickerview.GroupTuple
	panesGrouped     bool
	activeSessPlan   *pickerview.CompiledPlan
	evalErr          string
	lastClockRefresh time.Time
}

func (p *picker) clonePresetStateForPreview() presetState {
	cp := p.presets
	cp.sessionFilterIDs = slices.Clone(p.presets.sessionFilterIDs)
	cp.locFilterIDs = slices.Clone(p.presets.locFilterIDs)
	// Reuse the already-built immutable snapshot when Host/Mux scope is unchanged.
	cp.sessGroupByKey = nil
	cp.panesGroupByKey = nil
	return cp
}

func hasUserPickerConfig(pc config.PickerConfig) bool {
	return pc.DefaultState != "" ||
		pc.DefaultGroup != "" ||
		pc.DefaultPanes != "" ||
		pc.DefaultLocationState != "" ||
		pc.DefaultLocationGroup != "" ||
		len(pc.DefaultFilters) > 0 ||
		pc.DefaultView != "" ||
		len(pc.Filters) > 0 ||
		len(pc.States) > 0 ||
		len(pc.Groups) > 0 ||
		len(pc.Panes) > 0 ||
		len(pc.Views) > 0
}

func (p *picker) wireLocationPresets() {
	p.locations.syncPresets = p.prepareLocationPresets
	p.locations.presetGroupDimsFn = p.presetLocationGroupDims
	p.locations.presetGroupLabelFn = p.presetLocGroupLabel
}

func (p *picker) ensurePresets() *pickerview.Registry {
	p.wireLocationPresets()
	if p.presets.regReady {
		return p.presets.reg
	}
	p.presets.regReady = true
	p.presets.hasConfig = hasUserPickerConfig(p.Config.Picker)
	reg, err := pickerview.Compile(p.Config)
	if err != nil {
		p.presets.reg = nil
		p.presets.regErr = sanitizeAXQLDisplay(err.Error())
		return nil
	}
	p.presets.reg = reg
	p.presets.regErr = ""
	return reg
}

func (p *picker) syncConfigPresets(prev config.PickerConfig) {
	p.wireLocationPresets()
	if !reflect.DeepEqual(prev, p.Config.Picker) {
		p.resetPresetRegistry()
		if reg := p.ensurePresets(); reg != nil {
			p.reconcileActivePresets(reg)
		}
		return
	}
	p.invalidatePresetSnapshot()
}

func (p *picker) reconcileActivePresets(reg *pickerview.Registry) {
	if reg == nil {
		return
	}
	if !p.presets.revealUnfiltered {
		if id := p.resolveSessionStateID(); id != "" {
			if _, ok := reg.State(pickerview.TargetSessions, id); !ok {
				if sp, ok := reg.DefaultState(pickerview.TargetSessions); ok {
					p.setSessionStatePreset(sp.ID)
				}
			}
		}
	}
	if len(p.presets.sessionFilterIDs) > 0 {
		kept := p.presets.sessionFilterIDs[:0]
		for _, id := range p.presets.sessionFilterIDs {
			if _, ok := reg.Filter(pickerview.TargetSessions, id); ok {
				kept = append(kept, id)
			}
		}
		p.presets.sessionFilterIDs = kept
	}
	if id := p.resolvePanesPresetID(); id != pickerview.PanesOff {
		if _, ok := reg.PanesPreset(id); !ok {
			if pp, ok := reg.DefaultPanes(); ok {
				p.setPanesPreset(pp.ID)
			}
		}
	}
	if p.presets.locStateID != "" {
		if _, ok := reg.State(pickerview.TargetLocations, p.presets.locStateID); !ok {
			p.presets.locStateID = ""
		}
	}
	if len(p.presets.locFilterIDs) > 0 {
		kept := p.presets.locFilterIDs[:0]
		for _, id := range p.presets.locFilterIDs {
			if _, ok := reg.Filter(pickerview.TargetLocations, id); ok {
				kept = append(kept, id)
			}
		}
		p.presets.locFilterIDs = kept
	}
}

func (p *picker) resetPresetRegistry() {
	p.presets.regReady = false
	p.presets.reg = nil
	p.presets.regErr = ""
	p.presets.sessPlanKey, p.presets.sessPlan = "", nil
	p.presets.panesPlanKey, p.presets.panesPlan = "", nil
	p.presets.locPlanKey, p.presets.locPlan = "", nil
	p.invalidatePresetSnapshot()
}

func (p *picker) invalidatePresetSnapshot() {
	p.presets.snap = nil
	p.presets.snapFP = 0
	p.axql.namedSnap = nil
	p.axql.namedSnapFP = 0
}

func (p *picker) presetNow() time.Time {
	if p.presets.nowFn != nil {
		return p.presets.nowFn().UTC()
	}
	return time.Now().UTC()
}

// applyPresetDefaults applies explicit [picker] config defaults at startup
// while preserving zero-config default behavior and persisted ui.json prefs.
func (p *picker) applyPresetDefaults(rawPrefs uiPrefs) {
	reg := p.ensurePresets()
	if reg == nil {
		if p.presets.regErr != "" {
			p.notice = "Picker presets: " + p.presets.regErr
		}
		return
	}
	if !p.presets.hasConfig {
		return
	}

	pc := p.Config.Picker

	// Session state default (apply explicit default, or resolve when builtin default is disabled).
	hasCustomStateDef := pc.DefaultState != "" || slices.ContainsFunc(pc.States, func(s config.PickerStatePreset) bool {
		return (s.Target == "" || s.Target == config.PickerTargetSessions) && s.Default && s.IsEnabled()
	})
	curStateID := p.resolveSessionStateID()
	_, curStateEnabled := reg.State(pickerview.TargetSessions, curStateID)
	if hasCustomStateDef || (curStateID != "" && !curStateEnabled) {
		if sp, ok := reg.DefaultState(pickerview.TargetSessions); ok {
			p.setSessionStatePreset(sp.ID)
			if hasCustomStateDef || sp.ID != pickerview.StateTopLevel {
				p.presets.customDefaultInit = true
			}
		}
	}

	// Default session filters.
	if defs := reg.DefaultFilters(pickerview.TargetSessions); len(defs) > 0 {
		p.presets.sessionFilterIDs = slices.Clone(defs)
	}

	// Default session group (applies when ui.json has no saved GroupBy, or saved group is disabled).
	hasCustomGroupDef := pc.DefaultGroup != "" || slices.ContainsFunc(pc.Groups, func(g config.PickerGroupPreset) bool {
		return (g.Target == "" || g.Target == config.PickerTargetSessions) && g.Default && g.IsEnabled()
	})
	savedGroup := strings.TrimSpace(rawPrefs.GroupBy)
	if savedGroup == "" && hasCustomGroupDef {
		if gp, ok := reg.DefaultGroup(pickerview.TargetSessions); ok {
			p.groupBy = groupIDToPickerDim(gp.ID)
			p.collapsed = map[string]bool{}
		}
	} else if p.groupBy != "" && !strings.HasPrefix(p.groupBy, "tag:") {
		if _, ok := reg.Group(pickerview.TargetSessions, pickerDimToGroupID(p.groupBy)); !ok {
			if gp, ok := reg.DefaultGroup(pickerview.TargetSessions); ok {
				p.groupBy = groupIDToPickerDim(gp.ID)
				p.collapsed = map[string]bool{}
			}
		}
	}

	// Default Panes preset (honors persisted HideNonAgentPanes when no explicit default_panes,
	// and falls back to enabled registry default if the active preset is disabled).
	hasCustomPanesDef := pc.DefaultPanes != "" || slices.ContainsFunc(pc.Panes, func(pn config.PickerPanesPreset) bool {
		return pn.Default && pn.IsEnabled()
	})
	curPanesID := p.resolvePanesPresetID()
	_, curPanesEnabled := reg.PanesPreset(curPanesID)
	if hasCustomPanesDef || !curPanesEnabled {
		if pp, ok := reg.DefaultPanes(); ok {
			p.setPanesPreset(pp.ID)
		}
	}

	// Default Location state (only filters tree rows when explicitly configured in [picker]).
	hasCustomLocStateDef := pc.DefaultLocationState != "" || slices.ContainsFunc(pc.States, func(s config.PickerStatePreset) bool {
		return s.Target == config.PickerTargetLocations && s.Default && s.IsEnabled()
	})
	if hasCustomLocStateDef {
		if sp, ok := reg.DefaultState(pickerview.TargetLocations); ok {
			p.presets.locStateID = sp.ID
		}
	}

	// Default Location filters.
	if defs := reg.DefaultFilters(pickerview.TargetLocations); len(defs) > 0 {
		p.presets.locFilterIDs = slices.Clone(defs)
	}

	// Default Location group (applies when ui.json has no saved LocationsGroupBy, or saved group is disabled).
	hasCustomLocGroupDef := pc.DefaultLocationGroup != "" || slices.ContainsFunc(pc.Groups, func(g config.PickerGroupPreset) bool {
		return g.Target == config.PickerTargetLocations && g.Default && g.IsEnabled()
	})
	savedLocGroup := strings.TrimSpace(rawPrefs.LocationsGroupBy)
	if savedLocGroup == "" && hasCustomLocGroupDef {
		if gp, ok := reg.DefaultGroup(pickerview.TargetLocations); ok {
			p.locations.groupBy = groupIDToPickerDim(gp.ID)
		}
	} else if p.locations.groupBy != "" {
		if _, ok := reg.Group(pickerview.TargetLocations, pickerDimToGroupID(p.locations.groupBy)); !ok {
			if gp, ok := reg.DefaultGroup(pickerview.TargetLocations); ok {
				p.locations.groupBy = groupIDToPickerDim(gp.ID)
			}
		}
	}
}

func groupIDToPickerDim(id string) string {
	if id == "" || id == pickerview.GroupNone {
		return ""
	}
	if id == pickerview.GroupProject {
		return "tag:project"
	}
	return id
}

func pickerDimToGroupID(dim string) string {
	d := uistate.CanonicalGroupBy(dim)
	if d == "" {
		return pickerview.GroupNone
	}
	if d == "tag:project" {
		return pickerview.GroupProject
	}
	return d
}

// State ID <-> legacy scope/archive synchronization.

func legacyStateToID(scope scopeMode, archive retention.ArchiveFilter) string {
	if archive == retention.ArchivedOnly {
		return pickerview.StateArchived
	}
	if archive == retention.All {
		return ""
	}
	switch scope {
	case scopeMain:
		return pickerview.StateTopLevel
	case scopeLive:
		return pickerview.StateLiveTopLevel
	case scopeNeedsYou:
		return pickerview.StateNeedsYou
	case scopeWorking:
		return pickerview.StateWorking
	case scopeIdle:
		return pickerview.StateIdle
	case scopeAll:
		return pickerview.StateAll
	case scopeLiveAll:
		return pickerview.StateLive
	case scopeSubagents:
		return pickerview.StateSubagents
	default:
		return pickerview.StateTopLevel
	}
}

func nativeStateIDToLegacy(id string) (scopeMode, retention.ArchiveFilter, bool) {
	switch id {
	case pickerview.StateTopLevel:
		return scopeMain, retention.ActiveOnly, true
	case pickerview.StateLiveTopLevel:
		return scopeLive, retention.ActiveOnly, true
	case pickerview.StateNeedsYou:
		return scopeNeedsYou, retention.ActiveOnly, true
	case pickerview.StateWorking:
		return scopeWorking, retention.ActiveOnly, true
	case pickerview.StateIdle:
		return scopeIdle, retention.ActiveOnly, true
	case pickerview.StateAll:
		return scopeAll, retention.ActiveOnly, true
	case pickerview.StateLive:
		return scopeLiveAll, retention.ActiveOnly, true
	case pickerview.StateSubagents:
		return scopeSubagents, retention.ActiveOnly, true
	case pickerview.StateArchived:
		return scopeAll, retention.ArchivedOnly, true
	default:
		return scopeAll, retention.ActiveOnly, false
	}
}

func (p *picker) setSessionStatePreset(id string) {
	p.presets.revealUnfiltered = false
	p.presets.sessionStateID = id
	if sc, ar, ok := nativeStateIDToLegacy(id); ok {
		p.scope, p.archive = sc, ar
	} else {
		p.scope, p.archive = scopeAll, retention.ActiveOnly
	}
	p.presets.syncedScope = p.scope
	p.presets.syncedArchive = p.archive
}

func (p *picker) setRevealState(scope scopeMode, archive retention.ArchiveFilter) {
	reg := p.ensurePresets()
	if reg != nil {
		if id := legacyStateToID(scope, archive); id != "" {
			if _, ok := reg.State(pickerview.TargetSessions, id); ok {
				p.setSessionStatePreset(id)
				return
			}
		}
	}
	p.presets.revealUnfiltered = true
	p.presets.sessionStateID = ""
	p.scope, p.archive = scope, archive
	p.presets.syncedScope = p.scope
	p.presets.syncedArchive = p.archive
}

func (p *picker) applyLiveLocationsDefaultState() {
	if p.presets.customDefaultInit || !p.locations.selected.liveOnly || p.scope != scopeMain || p.archive != retention.ActiveOnly {
		return
	}
	reg := p.ensurePresets()
	if reg == nil {
		return
	}
	if _, ok := reg.State(pickerview.TargetSessions, pickerview.StateAll); ok {
		p.setSessionStatePreset(pickerview.StateAll)
		return
	}
	if _, ok := reg.State(pickerview.TargetSessions, pickerview.StateLive); ok {
		p.setSessionStatePreset(pickerview.StateLive)
		return
	}
	if sp, ok := reg.DefaultState(pickerview.TargetSessions); ok {
		p.setSessionStatePreset(sp.ID)
	}
}

func (p *picker) activateNeedsYouState() {
	reg := p.ensurePresets()
	if reg == nil {
		p.setSessionStatePreset(pickerview.StateNeedsYou)
		return
	}
	if _, ok := reg.State(pickerview.TargetSessions, pickerview.StateNeedsYou); ok {
		p.setSessionStatePreset(pickerview.StateNeedsYou)
		return
	}
	p.presets.revealUnfiltered = true
	p.presets.sessionStateID = ""
	p.scope, p.archive = scopeNeedsYou, retention.ActiveOnly
	p.presets.syncedScope = p.scope
	p.presets.syncedArchive = p.archive
}

func (p *picker) resolveSessionStateID() string {
	// If legacy fields were mutated directly (e.g. origin reveal or unit tests),
	// follow the mutated scope/archive seamlessly.
	if p.scope != p.presets.syncedScope || p.archive != p.presets.syncedArchive {
		p.presets.revealUnfiltered = false
		id := legacyStateToID(p.scope, p.archive)
		p.presets.sessionStateID = id
		p.presets.syncedScope = p.scope
		p.presets.syncedArchive = p.archive
		return id
	}
	if p.presets.revealUnfiltered {
		return ""
	}
	if p.presets.sessionStateID == "" {
		id := legacyStateToID(p.scope, p.archive)
		p.presets.sessionStateID = id
		p.presets.syncedScope = p.scope
		p.presets.syncedArchive = p.archive
		return id
	}
	return p.presets.sessionStateID
}

func (p *picker) setPanesPreset(id string) {
	if id == "" {
		id = pickerview.PanesOn
	}
	p.presets.panesPresetID = id
	p.hideNonAgentPanes = id == pickerview.PanesOff
	p.presets.syncedHidePanes = p.hideNonAgentPanes
}

func (p *picker) resolvePanesPresetID() string {
	if p.presets.panesPresetID == "" || p.hideNonAgentPanes != p.presets.syncedHidePanes {
		if p.hideNonAgentPanes {
			p.presets.panesPresetID = pickerview.PanesOff
		} else {
			p.presets.panesPresetID = pickerview.PanesOn
		}
		p.presets.syncedHidePanes = p.hideNonAgentPanes
	}
	return p.presets.panesPresetID
}

func (p *picker) hasCustomPanesConfig() bool {
	return len(p.Config.Picker.Panes) > 0 || p.Config.Picker.DefaultPanes != ""
}

func (p *picker) panesPresetLabel() string {
	id := p.resolvePanesPresetID()
	switch id {
	case "", pickerview.PanesOn:
		return "on"
	case pickerview.PanesOff:
		return "off"
	}
	if reg := p.ensurePresets(); reg != nil {
		if pp, ok := reg.PanesPreset(id); ok {
			return pp.Label
		}
	}
	return id
}

func (p *picker) isCustomSessionGroup(dim string) bool {
	if dim == "" || strings.HasPrefix(dim, "tag:") {
		return false
	}
	reg := p.ensurePresets()
	if reg == nil {
		return false
	}
	gp, ok := reg.Group(pickerview.TargetSessions, pickerDimToGroupID(dim))
	return ok && gp.NativeID == "" && len(gp.By) > 0
}

func (p *picker) isCustomLocationGroup(dim string) bool {
	if dim == "" {
		return false
	}
	reg := p.ensurePresets()
	if reg == nil {
		return false
	}
	gp, ok := reg.Group(pickerview.TargetLocations, pickerDimToGroupID(dim))
	return ok && gp.NativeID != pickerview.GroupHost && gp.NativeID != pickerview.GroupMux && len(gp.By) > 0
}

// Snapshot fingerprint & cached immutable LiveSnapshot (never built on redraw).

func (p *picker) presetSnapshotFingerprint() uint64 {
	h := fnv.New64a()
	var buf [8]byte
	writeNum := func(n int64) {
		binary.LittleEndian.PutUint64(buf[:], uint64(n))
		_, _ = h.Write(buf[:])
	}
	writeStr := func(s string) {
		_, _ = h.Write([]byte(s))
		_, _ = h.Write([]byte{0})
	}
	writeBool := func(v bool) {
		if v {
			_, _ = h.Write([]byte{1})
		} else {
			_, _ = h.Write([]byte{0})
		}
	}

	writeStr(p.hostFilter)
	writeStr(p.locations.muxFilter)
	writeStr(p.locations.scope)
	writeNum(int64(len(p.Sessions)))
	for i := range p.Sessions {
		s := &p.Sessions[i]
		key := sessionKey(s)
		m := p.Meta[key]
		writeStr(key)
		writeStr(s.Name)
		writeStr(s.Title)
		writeStr(s.Harness)
		writeStr(s.Model)
		writeStr(s.Dir)
		writeStr(s.Group)
		writeStr(s.Effort)
		writeStr(s.Parent)
		writeStr(s.Process)
		writeStr(s.Mux)
		writeNum(int64(len(s.Labels)))
		for _, lbl := range s.Labels {
			writeStr(lbl)
		}
		writeBool(s.Archived || m.Archived)
		writeBool(s.Managed || m.ManagedRunID != "")
		writeBool(s.ObservedOnly)
		writeBool(s.Subagent)
		writeBool(s.NonAgent || m.NonAgent)
		writeBool(m.Yolo || s.Bypass)
		writeBool(m.Unread)
		writeBool(m.Done)
		writeBool(m.Failed)
		writeBool(m.Detached)
		writeBool(m.DirGone)
		writeStr(m.State)
		writeStr(m.Activity)
		writeStr(m.Waiting)
		writeStr(m.Lifecycle)
		writeStr(m.DisplayPhase)
		writeStr(m.LocationKey)
		writeStr(m.LocationPath)
		writeStr(m.Mux)
		writeNum(view.ActivityTime(*s, m).UnixNano())
		if p.dismissed != nil {
			writeBool(p.dismissed[p.dismissal(s)])
		}
		if p.Targets != nil {
			writeStr(p.Targets.PreSave[key])
			writeStr(p.Targets.Preferred[key])
			for _, lk := range p.Targets.Keys[key] {
				writeStr(lk)
			}
		}
	}
	writeNum(int64(len(p.locations.records)))
	writeNum(int64(len(p.locations.live)))
	writeNum(int64(len(p.locations.remoteRecords)))
	writeNum(int64(len(p.locations.dismissed)))
	writeNum(int64(len(p.locations.nonAgentPanes)))
	writeNum(int64(p.locations.revision))
	writeBool(p.locations.unavailable)
	writeStr(p.locations.origin.Key())
	// Order-independent commutative map fold so direct test mutations invalidate cache.
	hashEntry := func(parts ...string) uint64 {
		eh := fnv.New64a()
		for _, part := range parts {
			_, _ = eh.Write([]byte(part))
			_, _ = eh.Write([]byte{0})
		}
		return eh.Sum64()
	}
	var locMix uint64
	for k, rec := range p.locations.records {
		liveTag := "0"
		if _, ok := p.locations.live[k]; ok {
			liveTag = "1"
		}
		locMix ^= hashEntry("r", k, liveTag, rec.Session, rec.Window, strconv.Itoa(len(rec.Agents)))
	}
	for k, rec := range p.locations.remoteRecords {
		shellTag := "0"
		if rec.ShellOnly {
			shellTag = "1"
		}
		locMix ^= hashEntry("rr", rec.Host, rec.Mux, k, shellTag, strconv.Itoa(len(rec.Agents)))
	}
	for k, pane := range p.locations.native {
		locMix ^= hashEntry("n", k, pane.Location.Key(), strconv.FormatBool(pane.Dead))
	}
	for k, loc := range p.locations.remoteLive {
		locMix ^= hashEntry("rl", k, loc.Key())
	}
	for k, pane := range p.locations.nonAgentPanes {
		locMix ^= hashEntry("na", k, pane.Location.Key(), pane.Cmd, pane.Start)
	}
	for dl := range p.locations.dismissed {
		locMix ^= hashEntry("dl", dl.scope, dl.host, dl.key)
	}
	writeNum(int64(locMix))
	writeNum(int64(len(p.Hosts)))
	for _, host := range p.Hosts {
		writeStr(host.Name)
		writeStr(host.State)
		writeStr(host.AXQLKey)
		writeNum(int64(host.Sessions))
	}
	return h.Sum64()
}

func (p *picker) liveSnapshotInput(scope pickerview.Scope) pickerview.SnapshotInput {
	l := &p.locations
	dismissed := map[string]bool{}
	if len(p.dismissed) > 0 {
		for i := range p.Sessions {
			s := &p.Sessions[i]
			if p.dismissed[p.dismissal(s)] {
				dismissed[sessionKey(s)] = true
			}
		}
	}

	// Use verified attachment evidence exclusively (never infer verified
	// session_locations from sidebar display records or unverified panes).
	var sessLocKeys map[string][]string
	if p.Targets != nil && len(p.Targets.Keys) > 0 {
		sessLocKeys = make(map[string][]string, len(p.Targets.Keys))
		for k, keys := range p.Targets.Keys {
			if len(keys) > 0 {
				sessLocKeys[k] = slices.Clone(keys)
			}
		}
	}

	var preSave map[string]string
	var prefLocs map[string]string
	if p.Targets != nil {
		preSave = p.Targets.PreSave
		prefLocs = p.Targets.Preferred
	}

	// Build Location inputs from picker's in-memory records + remoteRecords (zero disk I/O).
	type paneInfo struct {
		count    int
		notShell bool
	}
	paneStats := map[string]paneInfo{}
	if p.Inventory != nil && !l.unavailable {
		for i := range p.Inventory.Panes {
			pn := &p.Inventory.Panes[i]
			if !pn.Location.IsTarget() {
				continue
			}
			k := pn.Location.Key()
			st := paneStats[k]
			st.count++
			st.notShell = st.notShell || !pn.Shell() || pn.SessionID != ""
			paneStats[k] = st
		}
	}

	type parentAgg struct {
		loc       mux.Location
		host      string
		mux       string
		hasLive   bool
		allShell  bool
		hasChild  bool
		explicit  bool
		updatedAt time.Time
	}
	parentAggs := map[string]*parentAgg{}
	recordParent := func(loc mux.Location, host, muxName string, live, shellOnly bool, updatedAt time.Time, explicit bool) {
		pLoc := loc
		pLoc.WindowID, pLoc.Window = "", ""
		pk := host + "\x00" + canonicalParentKey(loc)
		agg := parentAggs[pk]
		if agg == nil {
			agg = &parentAgg{loc: pLoc, host: host, mux: muxName, allShell: true}
			parentAggs[pk] = agg
		} else if agg.mux == "" && muxName != "" {
			agg.mux = muxName
		}
		if explicit {
			agg.explicit = true
		} else {
			agg.hasChild = true
			if live {
				agg.hasLive = true
				if !shellOnly {
					agg.allShell = false
				}
			}
		}
		if updatedAt.After(agg.updatedAt) {
			agg.updatedAt = updatedAt
		}
	}

	locs := make([]pickerview.LocationInput, 0, len(l.records)+len(l.remoteRecords))
	for k, rec := range l.records {
		if l.dismissed[dismissedLocation{l.scope, "", k}] {
			continue
		}
		_, isLive := l.live[k]
		if l.unavailable {
			isLive = false
		}
		st := paneStats[k]
		shellOnly := isLive && st.count > 0 && !st.notShell
		recordParent(rec.Location, "", "", isLive, shellOnly, rec.LastSeen, rec.WindowID == "")
		locs = append(locs, pickerview.LocationInput{
			Location:     rec.Location,
			Live:         isLive,
			Origin:       l.origin.IsTarget() && k == l.origin.Key(),
			ShellOnly:    shellOnly,
			PaneCount:    st.count,
			HasPaneCount: isLive,
			WindowIndex:  rec.WindowIndex,
			HasWindowIdx: rec.WindowID != "",
			SessionCount: -1,
			Agents:       rec.Agents,
			Dirs:         rec.Dirs,
			UpdatedAt:    rec.LastSeen,
		})
	}
	for k, rec := range l.remoteRecords {
		if rec.Host == "" || rec.SessionID == "" || l.dismissed[dismissedLocation{l.scope, rec.Host, k}] {
			continue
		}
		rmux := remoteLocationMux(rec)
		recordParent(rec.Location, rec.Host, rmux, true, rec.ShellOnly, rec.LastSeen, rec.WindowID == "")
		locs = append(locs, pickerview.LocationInput{
			Location:     rec.Location,
			Host:         rec.Host,
			Mux:          rmux,
			Live:         true,
			ShellOnly:    rec.ShellOnly,
			SessionCount: -1,
			Agents:       rec.Agents,
			Dirs:         rec.Dirs,
			UpdatedAt:    rec.LastSeen,
		})
	}
	for _, agg := range parentAggs {
		if agg.explicit || !agg.hasChild {
			continue
		}
		locs = append(locs, pickerview.LocationInput{
			Location:     agg.loc,
			Host:         agg.host,
			Mux:          agg.mux,
			Live:         agg.hasLive,
			ShellOnly:    agg.hasLive && agg.allShell,
			SessionCount: -1,
			UpdatedAt:    agg.updatedAt,
		})
	}
	slices.SortFunc(locs, func(a, b pickerview.LocationInput) int {
		return cmp.Or(strings.Compare(a.Host, b.Host), strings.Compare(a.Location.Key(), b.Location.Key()))
	})

	hosts := make([]pickerview.HostInput, 0, max(1, len(p.Hosts)))
	seenLocal := false
	for _, h := range p.Hosts {
		if strings.EqualFold(h.Name, "local") {
			seenLocal = true
			hosts = append(hosts, pickerview.HostInput{
				Name:       "local",
				Key:        "host:local",
				Status:     "local",
				Configured: true,
			})
			continue
		}
		hosts = append(hosts, pickerview.HostInput{
			Name:       h.Name,
			RawAlias:   h.Name,
			Key:        h.AXQLKey,
			Status:     h.State,
			Configured: true,
		})
	}
	if !seenLocal {
		hosts = append([]pickerview.HostInput{{
			Name:       "local",
			Key:        "host:local",
			Status:     "local",
			Configured: true,
		}}, hosts...)
	}

	// Derive fallback Mux metadata from in-memory picker locations (native panes
	// and remembered records) so Scope.Mux preserves sessions even when bare
	// RowMeta.Mux was not populated (e.g. remembered history or unit fixtures).
	metaIn := p.Meta
	var metaCopy map[string]view.RowMeta
	setFallbackMux := func(key, muxName string) {
		if muxName == "" {
			return
		}
		if metaCopy == nil {
			metaCopy = make(map[string]view.RowMeta, len(p.Meta)+len(p.Sessions))
			for mk, mv := range p.Meta {
				metaCopy[mk] = mv
			}
		}
		rm := metaCopy[key]
		if rm.Mux == "" {
			rm.Mux = muxName
			metaCopy[key] = rm
		}
	}
	var rememberedMux map[string]string
	for i := range p.Sessions {
		s := &p.Sessions[i]
		if s.NonAgent || s.Host != "" {
			continue
		}
		key := sessionKey(s)
		rm := p.Meta[key]
		if rm.Mux != "" || s.Mux != "" {
			continue
		}
		if pane, ok := l.native[key]; ok && !pane.Dead && !l.unavailable {
			if owner := cmp.Or(locationOwner(pane.Location), l.backend()); owner != "" && owner != "composite" && owner != "none" {
				setFallbackMux(key, owner)
				continue
			}
		}
		if l.muxFilter != "" {
			if rememberedMux == nil {
				rememberedMux = make(map[string]string, len(l.records))
				for _, rec := range l.records {
					owner := cmp.Or(locationOwner(rec.Location), l.backend())
					if owner == "" || owner == "composite" || owner == "none" {
						continue
					}
					if l.muxFilter != "" && owner != l.muxFilter {
						continue
					}
					for _, aid := range rec.Agents {
						if aid != "" {
							rememberedMux[aid] = owner
						}
					}
				}
			}
			if owner := rememberedMux[key]; owner != "" {
				setFallbackMux(key, owner)
			}
		}
	}
	if metaCopy != nil {
		metaIn = metaCopy
	}

	return pickerview.SnapshotInput{
		Now:                   p.presetNow(),
		Scope:                 scope,
		MuxScope:              l.scope,
		Sessions:              p.Sessions,
		Meta:                  metaIn,
		Models:                p.Models,
		DismissedSessions:     dismissed,
		PreSaveKeys:           preSave,
		SessionLocationKeys:   sessLocKeys,
		PreferredLocationKeys: prefLocs,
		NonAgentPanes:         l.nonAgentPanes,
		Locations:             locs,
		Hosts:                 hosts,
	}
}

func (p *picker) liveSnapshot() (*pickerview.LiveSnapshot, error) {
	fp := p.presetSnapshotFingerprint()
	if p.presets.snap != nil && p.presets.snapFP == fp &&
		p.presets.snapHost == p.hostFilter && p.presets.snapMux == p.locations.muxFilter {
		return p.presets.snap, nil
	}

	snap, err := pickerview.BuildSnapshot(p.liveSnapshotInput(pickerview.Scope{
		Host: p.hostFilter,
		Mux:  p.locations.muxFilter,
	}))
	if err != nil {
		return nil, err
	}

	p.presets.snap = snap
	p.presets.snapFP = fp
	p.presets.snapHost = p.hostFilter
	p.presets.snapMux = p.locations.muxFilter
	p.presets.snapBuilds++
	p.presets.lastClockRefresh = snap.Now()
	return snap, nil
}

// remoteLocationMux extracts the trustworthy mux backend for a remote Location,
// stripping any peer-alias prefix ("host::") so peer aliases are never mistaken
// for multiplexer backend names.
func remoteLocationMux(rec RemoteLocation) string {
	if m := strings.ToLower(strings.TrimSpace(rec.Mux)); m != "" && m != "composite" && m != "none" {
		return m
	}
	inst := rec.Location.Instance
	if rec.Host != "" {
		if stripped, ok := strings.CutPrefix(inst, rec.Host+"::"); ok {
			inst = stripped
		}
	}
	if strings.HasPrefix(inst, "rex:") {
		return "rex"
	}
	if strings.HasPrefix(inst, "tern:") {
		return "tern"
	}
	if owner, _, ok := strings.Cut(inst, "::"); ok && owner != "" {
		return strings.ToLower(owner)
	}
	return ""
}

func sessionGroupMapKey(s session.Session) string {
	return sessionKey(&s) + "\x00" + s.Harness
}

func (p *picker) needsPresetSessionEval() bool {
	if p.presets.hasConfig || hasUserPickerConfig(p.Config.Picker) || p.presets.regErr != "" {
		return true
	}
	if len(p.presets.sessionFilterIDs) > 0 || p.presets.revealUnfiltered {
		return true
	}
	if p.mode == mNormal && p.isCustomSessionGroup(p.groupBy) {
		return true
	}
	if id := p.resolvePanesPresetID(); id != pickerview.PanesOn && id != pickerview.PanesOff {
		return true
	}
	if id := p.resolveSessionStateID(); id != "" {
		if _, _, ok := nativeStateIDToLegacy(id); !ok {
			return true
		}
	}
	return false
}

// Compiled plan caching and real AXQL evaluation for Sessions + Panes.

func (p *picker) compiledSessionPlan(reg *pickerview.Registry, stateID string, axqlGroupID string) (*pickerview.CompiledPlan, error) {
	extraKey := ""
	var extraWhere []axql.PredicateGroup
	if stateID == "" && (p.archive == retention.All || p.presets.revealUnfiltered) {
		const (
			delegExpr = `(COALESCE(labels, '') LIKE ax.parent=_% AND NOT COALESCE(labels, '') LIKE 'ax.parent= %' ESCAPE '\') OR (COALESCE(labels, '') LIKE '% ax.parent=_%' ESCAPE '\' AND NOT COALESCE(labels, '') LIKE '% ax.parent= %' ESCAPE '\')`
			subExpr   = "COALESCE(subagent, false) = true OR " + delegExpr
			topExpr   = "COALESCE(subagent, false) = false AND NOT (" + delegExpr + ")"
		)
		var pred string
		switch p.scope {
		case scopeMain:
			extraKey, pred = "all_main", topExpr
		case scopeLive:
			extraKey, pred = "all_live", "live = true AND ("+topExpr+")"
		case scopeNeedsYou:
			extraKey, pred = "all_needs_you", "live = true AND waiting IN ('input', 'auth', 'done')"
		case scopeWorking:
			extraKey, pred = "all_working", "live = true AND (COALESCE(activity, '') = 'working' OR COALESCE(waiting, '') = 'children')"
		case scopeIdle:
			extraKey, pred = "all_idle", "live = true AND COALESCE(activity, '') != 'working' AND COALESCE(waiting, '') NOT IN ('input', 'auth', 'done', 'children')"
		case scopeLiveAll:
			extraKey, pred = "all_live_all", "live = true"
		case scopeSubagents:
			extraKey, pred = "all_subagents", subExpr
		}
		if p.archive == retention.ActiveOnly {
			extraKey += "_active"
			if pred != "" {
				pred = "archived = false AND (" + pred + ")"
			} else {
				pred = "archived = false"
			}
		} else if p.archive == retention.ArchivedOnly {
			extraKey += "_archived"
			if pred != "" {
				pred = "archived = true AND (" + pred + ")"
			} else {
				pred = "archived = true"
			}
		}
		if pred != "" {
			extraWhere = []axql.PredicateGroup{{
				Label:      "scope:" + extraKey,
				Predicates: []string{pred},
			}}
		}
	}
	key := stateID + "|" + strings.Join(p.presets.sessionFilterIDs, ",") + "|" + axqlGroupID + "|" + extraKey
	if p.presets.sessPlan != nil && p.presets.sessPlanKey == key {
		return p.presets.sessPlan, nil
	}
	plan, err := reg.CompilePlan(pickerview.PlanSpec{
		Target:     pickerview.TargetSessions,
		StateID:    stateID,
		FilterIDs:  p.presets.sessionFilterIDs,
		ExtraWhere: extraWhere,
		GroupID:    axqlGroupID,
	})
	if err != nil {
		return nil, err
	}
	p.presets.sessPlanKey = key
	p.presets.sessPlan = plan
	return plan, nil
}

func (p *picker) compiledPanesPlan(reg *pickerview.Registry, panesID, axqlGroupID string) (*pickerview.CompiledPlan, bool, error) {
	key := panesID + "|" + axqlGroupID
	if p.presets.panesPlan != nil && p.presets.panesPlanKey == key {
		return p.presets.panesPlan, p.presets.panesPlanGrouped, nil
	}
	plan, grouped, err := reg.CompilePanesPlanForTable(panesID, axqlGroupID, nil)
	if err != nil {
		return nil, false, err
	}
	p.presets.panesPlanKey = key
	p.presets.panesPlan = plan
	p.presets.panesPlanGrouped = grouped
	return plan, grouped, nil
}

func (p *picker) evalSessionAndPanePresets() (visible, hidden []int) {
	p.baseBuf = slices.Grow(p.baseBuf[:0], len(p.Sessions))
	visible = p.baseBuf
	p.presets.sessGroupByKey = nil
	p.presets.panesGroupByKey = nil
	p.presets.panesGrouped = false
	p.presets.evalErr = ""

	if !p.needsPresetSessionEval() {
		for i := range p.Sessions {
			s := &p.Sessions[i]
			key := sessionKey(s)
			m := p.Meta[key]
			if !p.inBaseView(s, key, &m) {
				continue
			}
			if p.inScopePtr(s, &m) {
				visible = append(visible, i)
			} else if p.hiddenByTopLevelState(s, &m) {
				hidden = append(hidden, i)
			}
		}
		p.baseBuf = visible
		return visible, hidden
	}

	reg := p.ensurePresets()
	if reg == nil {
		p.presets.evalErr = cmp.Or(p.presets.regErr, "picker presets unavailable")
		p.notice = "Picker presets: " + p.presets.evalErr
		p.baseBuf = visible
		return visible, nil
	}

	stateID := p.resolveSessionStateID()
	if !p.presets.revealUnfiltered && stateID != "" {
		if _, ok := reg.State(pickerview.TargetSessions, stateID); !ok {
			if sp, ok := reg.DefaultState(pickerview.TargetSessions); ok {
				p.setSessionStatePreset(sp.ID)
				stateID = sp.ID
			}
		}
	}
	axqlGroupID := ""
	if p.mode == mNormal && p.isCustomSessionGroup(p.groupBy) {
		axqlGroupID = pickerDimToGroupID(p.groupBy)
	}

	plan, err := p.compiledSessionPlan(reg, stateID, axqlGroupID)
	if err != nil {
		p.presets.evalErr = sanitizeAXQLDisplay(err.Error())
		p.notice = "Picker presets: " + p.presets.evalErr
		p.baseBuf = visible
		return visible, nil
	}
	p.presets.activeSessPlan = plan

	snap, err := p.liveSnapshot()
	if err != nil {
		p.presets.evalErr = sanitizeAXQLDisplay(err.Error())
		p.notice = "Picker presets: " + p.presets.evalErr
		p.baseBuf = visible
		return visible, nil
	}

	// Detect empty or duplicate session/pane identities so AXQL filter membership
	// binds exclusively to unique validated row identities.
	sessFirst := make(map[string]int, len(p.Sessions))
	sessPreSaveFirst := make(map[string]int)
	paneFirst := make(map[string]int)
	var ambiguousSess, ambiguousPane []bool
	markAmbiguous := func(dst *[]bool, idx int) {
		if *dst == nil {
			*dst = make([]bool, len(p.Sessions))
		}
		(*dst)[idx] = true
	}
	for i := range p.Sessions {
		s := &p.Sessions[i]
		if p.dismissed != nil && p.dismissed[p.dismissal(s)] {
			continue
		}
		key := sessionKey(s)
		m := p.Meta[key]
		if s.NonAgent || m.NonAgent {
			if key == "" {
				markAmbiguous(&ambiguousPane, i)
			} else if prev, dup := paneFirst[key]; dup {
				markAmbiguous(&ambiguousPane, prev)
				markAmbiguous(&ambiguousPane, i)
			} else {
				paneFirst[key] = i
			}
			continue
		}
		if key == "" {
			markAmbiguous(&ambiguousSess, i)
			continue
		}
		if prev, dup := sessFirst[key]; dup {
			markAmbiguous(&ambiguousSess, prev)
			markAmbiguous(&ambiguousSess, i)
		} else {
			sessFirst[key] = i
		}
		axKey := key
		if s.Host == "" && p.Targets != nil {
			if pre := p.Targets.PreSave[key]; pre != "" {
				axKey = pre
			}
		}
		if prev, dup := sessPreSaveFirst[axKey]; dup {
			markAmbiguous(&ambiguousSess, prev)
			markAmbiguous(&ambiguousSess, i)
		} else {
			sessPreSaveFirst[axKey] = i
		}
	}

	sessRes, err := snap.Eval(context.Background(), plan)
	if err != nil {
		p.presets.evalErr = sanitizeAXQLDisplay(err.Error())
		p.notice = "Picker presets: " + p.presets.evalErr
		p.baseBuf = visible
		return visible, nil
	}
	matchedSessRows := make(map[int]bool, len(sessRes.Rows))
	if plan.GroupDimensions > 0 && len(sessRes.Rows) > 0 {
		p.presets.sessGroupByKey = make(map[string]pickerview.GroupTuple, len(sessRes.Rows))
	}
	for _, r := range sessRes.Rows {
		if r.RowIndex < 0 || r.RowIndex >= len(p.Sessions) {
			continue
		}
		if ambiguousSess != nil && ambiguousSess[r.RowIndex] {
			continue
		}
		matchedSessRows[r.RowIndex] = true
		if p.presets.sessGroupByKey != nil {
			p.presets.sessGroupByKey[sessionGroupMapKey(p.Sessions[r.RowIndex])] = r.Group
		}
	}

	var matchedPaneRows map[int]bool
	panesID := p.resolvePanesPresetID()
	if panesID != pickerview.PanesOff {
		if _, ok := reg.PanesPreset(panesID); !ok {
			if pp, ok := reg.DefaultPanes(); ok {
				p.setPanesPreset(pp.ID)
				panesID = pp.ID
			}
		}
	}
	if plan.IncludesPanes() && panesID != pickerview.PanesOff {
		panesPlan, grouped, err := p.compiledPanesPlan(reg, panesID, axqlGroupID)
		if err != nil {
			p.presets.evalErr = sanitizeAXQLDisplay(err.Error())
			p.notice = "Picker panes preset: " + p.presets.evalErr
		} else if !panesPlan.Disabled {
			pr, err := snap.Eval(context.Background(), panesPlan)
			if err != nil {
				p.presets.evalErr = sanitizeAXQLDisplay(err.Error())
				p.notice = "Picker panes preset: " + p.presets.evalErr
			} else {
				matchedPaneRows = make(map[int]bool, len(pr.Rows))
				p.presets.panesGrouped = grouped
				if grouped && panesPlan.GroupDimensions > 0 && len(pr.Rows) > 0 {
					p.presets.panesGroupByKey = make(map[string]pickerview.GroupTuple, len(pr.Rows))
				}
				for _, r := range pr.Rows {
					if r.RowIndex < 0 || r.RowIndex >= len(p.Sessions) {
						continue
					}
					if ambiguousPane != nil && ambiguousPane[r.RowIndex] {
						continue
					}
					matchedPaneRows[r.RowIndex] = true
					if p.presets.panesGroupByKey != nil {
						p.presets.panesGroupByKey[sessionGroupMapKey(p.Sessions[r.RowIndex])] = r.Group
					}
				}
			}
		}
	}

	trackHidden := plan.StatePreset != nil && plan.StatePreset.TracksHiddenSubagents && len(p.presets.sessionFilterIDs) == 0
	for i := range p.Sessions {
		s := &p.Sessions[i]
		key := sessionKey(s)
		if p.dismissed != nil && p.dismissed[p.dismissal(s)] {
			continue
		}
		m := p.Meta[key]
		if s.NonAgent || m.NonAgent {
			if !matchedPaneRows[i] {
				continue
			}
			if !p.includeNonAgentLocationRow(s, key, &m) {
				continue
			}
			if p.hostFilter != "" && view.HostLabel(s.Host) != p.hostFilter {
				continue
			}
			if p.groupFilter != "" && s.Group != p.groupFilter {
				continue
			}
			visible = append(visible, i)
			continue
		}

		if !p.includeLocationRow(s, key, &m) {
			continue
		}
		if p.hostFilter != "" && view.HostLabel(s.Host) != p.hostFilter {
			continue
		}
		if p.groupFilter != "" && s.Group != p.groupFilter {
			continue
		}
		if matchedSessRows[i] {
			visible = append(visible, i)
		} else if trackHidden && !s.Archived && p.hiddenByTopLevelState(s, &m) {
			hidden = append(hidden, i)
		}
	}
	p.baseBuf = visible
	return visible, hidden
}

// Location tree preset evaluation (State + Filters + Multi-field Group with ancestor preservation).

func (p *picker) prepareLocationPresets() {
	l := &p.locations
	l.presetFilterActive = false
	l.presetMatched = nil
	l.presetAncestors = nil
	l.presetGroupActive = false
	l.presetGroup = nil

	locState := p.presets.locStateID
	if locState == pickerview.LocStateAll {
		locState = ""
	}
	hasFilter := locState != "" || len(p.presets.locFilterIDs) > 0
	customGroup := p.isCustomLocationGroup(l.groupBy)
	if !hasFilter && !customGroup {
		return
	}

	reg := p.ensurePresets()
	if reg == nil {
		p.presets.evalErr = cmp.Or(p.presets.regErr, "picker presets unavailable")
		p.notice = "Location presets: " + p.presets.evalErr
		l.presetFilterActive = hasFilter
		l.presetMatched = map[string]bool{}
		l.presetAncestors = map[string]bool{}
		return
	}
	if locState != "" {
		if _, ok := reg.State(pickerview.TargetLocations, locState); !ok {
			p.presets.locStateID = ""
			locState = ""
			hasFilter = len(p.presets.locFilterIDs) > 0
			if !hasFilter && !customGroup {
				return
			}
		}
	}

	groupID := ""
	if customGroup {
		groupID = pickerDimToGroupID(l.groupBy)
	}
	planKey := locState + "|" + strings.Join(p.presets.locFilterIDs, ",") + "|" + groupID
	var plan *pickerview.CompiledPlan
	var err error
	if p.presets.locPlan != nil && p.presets.locPlanKey == planKey {
		plan = p.presets.locPlan
	} else {
		plan, err = reg.CompilePlan(pickerview.PlanSpec{
			Target:    pickerview.TargetLocations,
			StateID:   locState,
			FilterIDs: p.presets.locFilterIDs,
			GroupID:   groupID,
		})
		if err != nil {
			p.presets.evalErr = sanitizeAXQLDisplay(err.Error())
			p.notice = "Location presets: " + p.presets.evalErr
			l.presetFilterActive = hasFilter
			l.presetMatched = map[string]bool{}
			l.presetAncestors = map[string]bool{}
			return
		}
		p.presets.locPlanKey = planKey
		p.presets.locPlan = plan
	}

	snap, err := p.liveSnapshot()
	if err != nil {
		p.presets.evalErr = sanitizeAXQLDisplay(err.Error())
		p.notice = "Location presets: " + p.presets.evalErr
		l.presetFilterActive = hasFilter
		l.presetMatched = map[string]bool{}
		l.presetAncestors = map[string]bool{}
		return
	}
	res, err := snap.Eval(context.Background(), plan)
	if err != nil {
		p.presets.evalErr = sanitizeAXQLDisplay(err.Error())
		p.notice = "Location presets: " + p.presets.evalErr
		l.presetFilterActive = hasFilter
		l.presetMatched = map[string]bool{}
		l.presetAncestors = map[string]bool{}
		return
	}

	if hasFilter {
		l.presetFilterActive = true
		l.presetMatched = make(map[string]bool, len(res.Rows))
		l.presetAncestors = make(map[string]bool, len(res.Rows))
		for _, r := range res.Rows {
			if r.Location == nil {
				continue
			}
			l.presetMatched[r.Location.Host+"\x00"+r.Location.RawKey] = true
			if r.Location.Kind == axql.LocationKindConcrete && r.Location.ParentRawKey != "" {
				l.presetAncestors[r.Location.Host+"\x00"+r.Location.ParentRawKey] = true
			}
		}
	}
	if customGroup && plan.GroupDimensions > 0 {
		l.presetGroupActive = true
		l.presetGroup = make(map[string]pickerview.GroupTuple, len(res.Rows))
		for _, r := range res.Rows {
			if r.Location == nil {
				continue
			}
			l.presetGroup[r.Location.Host+"\x00"+r.Location.RawKey] = r.Group
		}
	}
}

// Clock-relative preset refresh (in-memory only, zero disk/network/reindex).
// Named views remain pinned to their displayed snapshot while open so a timer
// never steals editor focus or silently retargets Enter; they re-evaluate with
// a fresh clock on explicit r refresh, reopen, or f control changes.

func (p *picker) tickPresetClock(now time.Time) bool {
	hasNativeClock := (p.presets.sessPlan != nil && p.presets.sessPlan.UsesClock) ||
		(p.presets.panesPlan != nil && p.presets.panesPlan.UsesClock) ||
		(p.presets.locPlan != nil && p.presets.locPlan.UsesClock)
	if !hasNativeClock {
		return false
	}
	if now.Sub(p.presets.lastClockRefresh) < presetClockRefreshInterval {
		return false
	}
	p.invalidatePresetSnapshot()
	if p.presets.locPlan != nil && p.presets.locPlan.UsesClock {
		p.locations.rebuild()
	}
	p.recompute()
	return true
}

// State / Group / Panes menu & label helpers (100% zero-config parity + full config support).

type presetStateItem struct {
	id      string
	label   string
	scope   scopeMode
	archive retention.ArchiveFilter
}

func (p *picker) presetStateChoices() []presetStateItem {
	if !p.presets.hasConfig && !hasUserPickerConfig(p.Config.Picker) {
		out := make([]presetStateItem, len(stateChoices))
		for i, c := range stateChoices {
			out[i] = presetStateItem{id: legacyStateToID(c.scope, c.archive), label: c.label, scope: c.scope, archive: c.archive}
		}
		return out
	}
	reg := p.ensurePresets()
	if reg == nil {
		out := make([]presetStateItem, len(stateChoices))
		for i, c := range stateChoices {
			out[i] = presetStateItem{id: legacyStateToID(c.scope, c.archive), label: c.label, scope: c.scope, archive: c.archive}
		}
		return out
	}
	states := reg.States(pickerview.TargetSessions)
	out := make([]presetStateItem, 0, len(states))
	for _, s := range states {
		sc, ar, _ := nativeStateIDToLegacy(s.ID)
		out = append(out, presetStateItem{id: s.ID, label: s.Label, scope: sc, archive: ar})
	}
	return out
}

func (p *picker) presetStateLabel() string {
	id := p.resolveSessionStateID()
	if p.presets.hasConfig || hasUserPickerConfig(p.Config.Picker) {
		if reg := p.ensurePresets(); reg != nil && id != "" {
			if sp, ok := reg.State(pickerview.TargetSessions, id); ok {
				return sp.Label
			}
		}
	}
	for _, choice := range stateChoices {
		if choice.scope == p.scope && choice.archive == p.archive {
			return choice.label
		}
	}
	if p.archive == retention.All {
		if p.scope == scopeAll {
			return "All + archived"
		}
		if p.scope == scopeMain {
			return "Top-level + archived"
		}
		return "Top-level"
	}
	return "Filtered"
}

func (p *picker) presetGroupByDims(base []string) []string {
	if !p.presets.hasConfig && !hasUserPickerConfig(p.Config.Picker) {
		return base
	}
	reg := p.ensurePresets()
	if reg == nil {
		return base
	}
	enabled := make(map[string]bool)
	for _, gp := range reg.Groups(pickerview.TargetSessions) {
		enabled[groupIDToPickerDim(gp.ID)] = true
	}
	out := make([]string, 0, len(base)+len(enabled))
	seen := map[string]bool{}
	for _, d := range base {
		if d != "" && !strings.HasPrefix(d, "tag:") && !enabled[d] {
			continue
		}
		if !seen[d] {
			seen[d] = true
			out = append(out, d)
		}
	}
	for _, gp := range reg.Groups(pickerview.TargetSessions) {
		dim := groupIDToPickerDim(gp.ID)
		if !gp.Builtin || gp.NativeID == "" || gp.Default {
			if !seen[dim] {
				seen[dim] = true
				out = append(out, dim)
			}
		}
	}
	if cur := uistate.CanonicalGroupBy(p.groupBy); cur != "" && !seen[cur] {
		if _, ok := reg.Group(pickerview.TargetSessions, pickerDimToGroupID(cur)); ok || strings.HasPrefix(cur, "tag:") {
			out = append(out, cur)
		}
	}
	return out
}

func (p *picker) presetGroupLabel(dim string) string {
	if p.presets.hasConfig || hasUserPickerConfig(p.Config.Picker) {
		if reg := p.ensurePresets(); reg != nil {
			if gp, ok := reg.Group(pickerview.TargetSessions, pickerDimToGroupID(dim)); ok {
				return gp.Label
			}
		}
	}
	return groupLabel(dim)
}

func (p *picker) presetLocationGroupDims() []string {
	l := &p.locations
	dims := l.groupDims()
	if !p.presets.hasConfig && !hasUserPickerConfig(p.Config.Picker) {
		if l.groupBy != "" && !slices.Contains(dims, l.groupBy) {
			if reg := p.ensurePresets(); reg != nil {
				if _, ok := reg.Group(pickerview.TargetLocations, pickerDimToGroupID(l.groupBy)); ok {
					dims = append(dims, l.groupBy)
				}
			}
		}
		return dims
	}
	reg := p.ensurePresets()
	if reg == nil {
		return dims
	}
	enabled := map[string]bool{}
	for _, gp := range reg.Groups(pickerview.TargetLocations) {
		enabled[groupIDToPickerDim(gp.ID)] = true
	}
	out := make([]string, 0, len(dims)+len(enabled))
	seen := map[string]bool{}
	for _, d := range dims {
		if d != "" && !enabled[d] {
			continue
		}
		seen[d] = true
		out = append(out, d)
	}
	for _, gp := range reg.Groups(pickerview.TargetLocations) {
		dim := groupIDToPickerDim(gp.ID)
		if dim == "" || seen[dim] {
			continue
		}
		if gp.NativeID == pickerview.GroupHost || gp.NativeID == pickerview.GroupMux {
			continue
		}
		if !gp.Builtin || gp.NativeID == "" || gp.Default || l.groupBy == dim {
			seen[dim] = true
			out = append(out, dim)
		}
	}
	return out
}

func (p *picker) presetLocGroupLabel(dim string) string {
	if dim == "" {
		return "None"
	}
	if reg := p.ensurePresets(); reg != nil {
		if gp, ok := reg.Group(pickerview.TargetLocations, pickerDimToGroupID(dim)); ok {
			return gp.Label
		}
	}
	return locGroupLabel(dim)
}

func (p *picker) customPivotKey(s session.Session) (key, label string, ok bool) {
	if !p.isCustomSessionGroup(p.groupBy) {
		return "", "", false
	}
	sk := sessionKey(&s)
	gk := sessionGroupMapKey(s)
	if s.NonAgent || p.Meta[sk].NonAgent {
		if p.presets.panesGrouped {
			if gt, found := p.presets.panesGroupByKey[gk]; found {
				return "axql:" + gt.Key, strings.Join(gt.Labels, " / "), true
			}
		}
		return "\xffnonagent", "Non-agent panes", true
	}
	if gt, found := p.presets.sessGroupByKey[gk]; found {
		return "axql:" + gt.Key, strings.Join(gt.Labels, " / "), true
	}
	return "\x00ungrouped", "(none)", true
}

func (p *picker) choosePanesOrToggle() {
	id := p.resolvePanesPresetID()
	if !p.hasCustomPanesConfig() && (id == pickerview.PanesOn || id == pickerview.PanesOff) {
		p.toggleNonAgentPanesBinary()
		return
	}
	reg := p.ensurePresets()
	if reg == nil {
		p.toggleNonAgentPanesBinary()
		return
	}
	panes := reg.Panes()
	if len(panes) == 0 {
		return
	}
	labels := make([]string, len(panes))
	curLabel := ""
	for i, pn := range panes {
		labels[i] = pn.Label
		if pn.ID == id {
			curLabel = pn.Label
		}
	}
	if p.cycleView("Panes", labels, curLabel, p.cycleMenu(keys.TogglePanes), func(p *picker, i int) {
		p.setPanesPreset(panes[i].ID)
		if p.hideNonAgentPanes {
			for _, s := range p.Sessions {
				if s.NonAgent {
					delete(p.marks, session.Key(s))
				}
			}
			p.clearVisual()
		}
	}) {
		p.saveCurrentPrefs()
		p.flash("Panes: " + p.panesPresetLabel())
	}
}

func (p *picker) toggleNonAgentPanesBinary() {
	nextHide := !p.hideNonAgentPanes
	if nextHide {
		p.setPanesPreset(pickerview.PanesOff)
		for _, s := range p.Sessions {
			if s.NonAgent {
				delete(p.marks, session.Key(s))
			}
		}
		p.clearVisual()
	} else {
		p.setPanesPreset(pickerview.PanesOn)
	}
	p.saveCurrentPrefs()
	p.recompute()
	if p.hideNonAgentPanes {
		p.flash("Non-agent panes hidden")
	} else {
		p.flash("Non-agent panes shown")
	}
}

// Toolbar segments for active filters.

func (p *picker) activeFiltersCount() int {
	n := len(p.presets.sessionFilterIDs) + len(p.presets.locFilterIDs)
	if p.presets.locStateID != "" && p.presets.locStateID != pickerview.LocStateAll {
		n++
	}
	return n
}

func (p *picker) filtersToolbarSegment() string {
	n := p.activeFiltersCount()
	if n == 0 {
		return ""
	}
	reg := p.ensurePresets()
	if n == 1 && reg != nil {
		if len(p.presets.sessionFilterIDs) == 1 {
			if fp, ok := reg.Filter(pickerview.TargetSessions, p.presets.sessionFilterIDs[0]); ok {
				return view.ANSI("2", "Filters: ") + view.ANSI("36", "↻ ") + view.ANSI("1;36", fp.Label)
			}
		} else if p.presets.locStateID != "" && p.presets.locStateID != pickerview.LocStateAll {
			if sp, ok := reg.State(pickerview.TargetLocations, p.presets.locStateID); ok {
				return view.ANSI("2", "Filters: ") + view.ANSI("36", "↻ ") + view.ANSI("1;36", sp.Label)
			}
		} else if len(p.presets.locFilterIDs) == 1 {
			if fp, ok := reg.Filter(pickerview.TargetLocations, p.presets.locFilterIDs[0]); ok {
				return view.ANSI("2", "Filters: ") + view.ANSI("36", "↻ ") + view.ANSI("1;36", fp.Label)
			}
		}
	}
	return view.ANSI("2", "Filters: ") + view.ANSI("36", "↻ ") + view.ANSI("1;36", strconv.Itoa(n)+" active")
}

func (p *picker) resetPresetSelections() {
	p.presets.sessionFilterIDs = nil
	p.presets.locStateID = ""
	p.presets.locFilterIDs = nil
	p.presets.revealUnfiltered = false
	reg := p.ensurePresets()
	if reg != nil {
		if _, ok := reg.State(pickerview.TargetSessions, pickerview.StateTopLevel); ok {
			p.setSessionStatePreset(pickerview.StateTopLevel)
		} else if sp, ok := reg.DefaultState(pickerview.TargetSessions); ok {
			p.setSessionStatePreset(sp.ID)
		}
		curPanes := p.resolvePanesPresetID()
		_, curPanesEnabled := reg.PanesPreset(curPanes)
		if !curPanesEnabled || (curPanes != pickerview.PanesOn && curPanes != pickerview.PanesOff) {
			if _, ok := reg.PanesPreset(pickerview.PanesOn); ok {
				p.setPanesPreset(pickerview.PanesOn)
			} else if pp, ok := reg.DefaultPanes(); ok {
				p.setPanesPreset(pp.ID)
			}
		}
	} else {
		p.setSessionStatePreset(pickerview.StateTopLevel)
		if id := p.resolvePanesPresetID(); id != pickerview.PanesOn && id != pickerview.PanesOff {
			p.setPanesPreset(pickerview.PanesOn)
		}
	}
	p.invalidatePresetSnapshot()
}

// Unified discoverable Filters & Presets menu (reuses menuState + frameBox idioms;
// leaves room for named SELECT views in the next workspace handoff).

type presetMenuKind uint8

const (
	pmSection presetMenuKind = iota
	pmSessionFilter
	pmLocationState
	pmLocationFilter
	pmPanesPreset
	pmNamedViews
)

type presetMenuItem struct {
	kind   presetMenuKind
	id     string
	label  string
	detail string
}

func (p *picker) buildPresetMenuItems(reg *pickerview.Registry) []presetMenuItem {
	var items []presetMenuItem
	appendSessionFilters := func() {
		filters := reg.Filters(pickerview.TargetSessions)
		if len(filters) == 0 {
			return
		}
		items = append(items, presetMenuItem{kind: pmSection, label: "Session Filters"})
		for _, f := range filters {
			detail := ""
			if f.Set != "" {
				detail = "or:" + f.Set
			}
			items = append(items, presetMenuItem{kind: pmSessionFilter, id: f.ID, label: f.Label, detail: detail})
		}
	}
	appendLocationControls := func() {
		if !p.locations.hasSidebar() && len(p.locations.records) == 0 && len(p.locations.remoteRecords) == 0 {
			return
		}
		states := reg.States(pickerview.TargetLocations)
		if len(states) > 0 {
			items = append(items, presetMenuItem{kind: pmSection, label: "Location State"})
			for _, s := range states {
				items = append(items, presetMenuItem{kind: pmLocationState, id: s.ID, label: s.Label})
			}
		}
		filters := reg.Filters(pickerview.TargetLocations)
		if len(filters) > 0 {
			items = append(items, presetMenuItem{kind: pmSection, label: "Location Filters"})
			for _, f := range filters {
				detail := ""
				if f.Set != "" {
					detail = "or:" + f.Set
				}
				items = append(items, presetMenuItem{kind: pmLocationFilter, id: f.ID, label: f.Label, detail: detail})
			}
		}
	}
	appendPanes := func() {
		if !p.hasNonAgentPanes() && !p.hideNonAgentPanes && !p.hasCustomPanesConfig() {
			return
		}
		panes := reg.Panes()
		if len(panes) == 0 {
			return
		}
		items = append(items, presetMenuItem{kind: pmSection, label: "Panes"})
		for _, pn := range panes {
			items = append(items, presetMenuItem{kind: pmPanesPreset, id: pn.ID, label: pn.Label})
		}
	}

	appendViews := func() {
		views := reg.Views()
		if len(views) == 0 {
			return
		}
		items = append(items, presetMenuItem{kind: pmSection, label: "Views"})
		items = append(items, presetMenuItem{
			kind:   pmNamedViews,
			id:     "axql_views",
			label:  "AXQL views",
			detail: fmt.Sprintf("%d available", len(views)),
		})
	}

	if p.locations.focused {
		appendLocationControls()
		appendSessionFilters()
		appendPanes()
		appendViews()
	} else {
		appendSessionFilters()
		appendLocationControls()
		appendPanes()
		appendViews()
	}
	return items
}

func (p *picker) presetMenuItemActive(it presetMenuItem) bool {
	switch it.kind {
	case pmSessionFilter:
		return slices.Contains(p.presets.sessionFilterIDs, it.id)
	case pmLocationState:
		cur := cmp.Or(p.presets.locStateID, pickerview.LocStateAll)
		return cur == it.id
	case pmLocationFilter:
		return slices.Contains(p.presets.locFilterIDs, it.id)
	case pmPanesPreset:
		return p.resolvePanesPresetID() == it.id
	}
	return false
}

func (p *picker) togglePresetMenuItem(it presetMenuItem) {
	switch it.kind {
	case pmSessionFilter:
		if p.axqlFilter.active {
			p.exitAXQLFilterPreserving("state")
		}
		if idx := slices.Index(p.presets.sessionFilterIDs, it.id); idx >= 0 {
			p.presets.sessionFilterIDs = slices.Delete(p.presets.sessionFilterIDs, idx, idx+1)
		} else {
			p.presets.sessionFilterIDs = append(p.presets.sessionFilterIDs, it.id)
		}
		p.recompute()
	case pmLocationState:
		p.clearLocationQuery()
		if it.id == pickerview.LocStateAll {
			p.presets.locStateID = ""
		} else {
			p.presets.locStateID = it.id
		}
		p.locations.rebuild()
		p.recompute()
	case pmLocationFilter:
		p.clearLocationQuery()
		if idx := slices.Index(p.presets.locFilterIDs, it.id); idx >= 0 {
			p.presets.locFilterIDs = slices.Delete(p.presets.locFilterIDs, idx, idx+1)
		} else {
			p.presets.locFilterIDs = append(p.presets.locFilterIDs, it.id)
		}
		p.locations.rebuild()
		p.recompute()
	case pmPanesPreset:
		p.setPanesPreset(it.id)
		if p.hideNonAgentPanes {
			for _, s := range p.Sessions {
				if s.NonAgent {
					delete(p.marks, session.Key(s))
				}
			}
			p.clearVisual()
		}
		p.saveCurrentPrefs()
		p.recompute()
	}
}

func (p *picker) clearPresetFilters() {
	changedLoc := p.presets.locStateID != "" || len(p.presets.locFilterIDs) > 0
	p.presets.sessionFilterIDs = nil
	p.presets.locStateID = ""
	p.presets.locFilterIDs = nil
	if changedLoc {
		p.locations.rebuild()
	}
	p.recompute()
}

func (p *picker) openPresetMenu() {
	reg := p.ensurePresets()
	if reg == nil {
		p.notice = "Picker presets: " + cmp.Or(p.presets.regErr, "unavailable")
		return
	}
	items := p.buildPresetMenuItems(reg)
	if len(items) == 0 {
		p.flash("No preset filters available")
		return
	}

	// Build selectable indices (skip section headings during cursor navigation).
	selectable := make([]int, 0, len(items))
	for i, it := range items {
		if it.kind != pmSection {
			selectable = append(selectable, i)
		}
	}
	if len(selectable) == 0 {
		return
	}

	openViews := false
	p.withSuspendedAXQLEditorModes(func() {
		menu := &menuState{controls: []menuControl{
			{"space/enter toggle", ev{t: evEnter}},
			{"c clear", ev{t: evRune, r: 'c'}},
			{"Esc done", ev{t: evEsc}},
		}}
		defer menu.stopHold()

		for {
			height := menu.viewport(len(selectable), max(1, p.sc.rows-10))
			p.sc.render(p.overlay(p.presetMenuBox(items, selectable, menu, height)))
			e, handled := menu.next(p.sc, len(selectable), true, ev{t: evEnter})
			if handled {
				continue
			}
			switch e.t {
			case evEsc, evCtrlC:
				return
			case evEnter:
				it := items[selectable[menu.cursor]]
				if it.kind == pmNamedViews {
					openViews = true
					return
				}
				p.togglePresetMenuItem(it)
			case evRune:
				switch e.r {
				case ' ':
					it := items[selectable[menu.cursor]]
					if it.kind == pmNamedViews {
						openViews = true
						return
					}
					p.togglePresetMenuItem(it)
				case 'c', 'x':
					p.clearPresetFilters()
				case 'q':
					return
				}
			}
		}
	})
	if openViews {
		p.openNamedPickerViews()
	}
}

func (p *picker) presetMenuBox(items []presetMenuItem, selectable []int, menu *menuState, height int) []string {
	title := view.ANSI("1;36", "Filters & Presets")
	if n := p.activeFiltersCount(); n > 0 {
		title += "  " + view.ANSI("2", fmt.Sprintf("%d active", n))
	}
	header := []string{title}

	selectedItemIdx := -1
	if menu.cursor >= 0 && menu.cursor < len(selectable) {
		selectedItemIdx = selectable[menu.cursor]
	}

	itemMark := func(it presetMenuItem) string {
		if it.kind == pmNamedViews {
			return "▸"
		}
		active := p.presetMenuItemActive(it)
		if it.kind == pmLocationState || it.kind == pmPanesPreset {
			if active {
				return "(•)"
			}
			return "( )"
		}
		if active {
			return "[x]"
		}
		return "[ ]"
	}

	maxRows := max(4, p.sc.rows-8)
	startSel := menu.top
	endSel := min(len(selectable), menu.top+height)
	type presetVisLine struct {
		section string
		itemIdx int
	}
	buildVisible := func(fromSel int) ([]presetVisLine, bool) {
		var vis []presetVisLine
		lastSection := -1
		cursorShown := false
		for sIdx := fromSel; sIdx < endSel && len(vis) < maxRows; sIdx++ {
			idx := selectable[sIdx]
			sec := -1
			for k := idx - 1; k >= 0; k-- {
				if items[k].kind == pmSection {
					sec = k
					break
				}
			}
			if sec >= 0 && sec != lastSection && len(vis) < maxRows {
				lastSection = sec
				vis = append(vis, presetVisLine{section: items[sec].label, itemIdx: -1})
			}
			if len(vis) >= maxRows {
				break
			}
			if idx == selectedItemIdx {
				cursorShown = true
			}
			vis = append(vis, presetVisLine{itemIdx: idx})
		}
		return vis, cursorShown
	}
	vis, cursorShown := buildVisible(startSel)
	for !cursorShown && startSel < menu.cursor && startSel+1 < len(selectable) {
		startSel++
		endSel = min(len(selectable), startSel+height)
		vis, cursorShown = buildVisible(startSel)
	}

	width := 46
	for _, vl := range vis {
		if vl.itemIdx < 0 {
			width = max(width, view.Width("── "+vl.section))
			continue
		}
		it := items[vl.itemIdx]
		detailSuffix := ""
		if it.detail != "" {
			detailSuffix = " (" + it.detail + ")"
		}
		width = max(width, view.Width("  "+itemMark(it)+" "+it.label+detailSuffix))
	}
	if p.sc != nil && p.sc.cols > 8 {
		width = min(width, p.sc.cols-6)
	}
	body := make([]string, 0, len(vis))
	for _, vl := range vis {
		if vl.itemIdx < 0 {
			body = append(body, view.ANSI("2", "── "+vl.section))
			continue
		}
		it := items[vl.itemIdx]
		mark := itemMark(it)
		if vl.itemIdx == selectedItemIdx {
			row := "› " + mark + " " + it.label
			if it.detail != "" {
				row += " (" + it.detail + ")"
			}
			body = append(body, view.HighlightRow(row, width, true))
		} else {
			row := "  " + mark + " " + it.label
			if it.detail != "" {
				row += " " + view.ANSI("2", "("+it.detail+")")
			}
			body = append(body, row)
		}
	}
	return menu.box(p.sc, width, header, body)
}
