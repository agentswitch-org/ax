package finder

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/agentswitch-org/ax/internal/axql"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/keys"
	"github.com/agentswitch-org/ax/internal/pickerview"
	"github.com/agentswitch-org/ax/internal/service"
	"github.com/agentswitch-org/ax/internal/view"
)

// namedViewControls holds the user's active view-level scope, state, panes,
// filter, and per-row scalar grouping settings for a named read-only SELECT view.
type namedViewControls struct {
	host      string
	stateID   string
	panesID   string
	filterIDs []string
	groupID   string
}

func (c namedViewControls) clone() namedViewControls {
	cp := c
	cp.filterIDs = slices.Clone(c.filterIDs)
	return cp
}

func (c namedViewControls) hasWhereRefinements() bool {
	return c.stateID != "" || c.panesID != "" || len(c.filterIDs) > 0
}

func (c namedViewControls) hasGroupRefinement() bool {
	return c.groupID != "" && c.groupID != pickerview.GroupNone
}

func (c namedViewControls) hasAnyRefinements() bool {
	return c.hasWhereRefinements() || c.hasGroupRefinement()
}

// namedViewMeta attaches active named-view identity and user controls onto a
// shared axqlResultSet so toolbar, grouping, refresh, and result-mode f controls
// reuse the single shared typed table without clobbering unfinished Q drafts.
type namedViewMeta struct {
	viewID              string
	label               string
	entity              string
	usesPanes           bool
	transcript          bool
	muxFilter           string
	controls            namedViewControls
	stateLabel          string
	panesLabel          string
	filterLabels        []string
	groupLabel          string
	hasWhereRefinements bool
	hasAnyRefinements   bool
	usesClock           bool
	planKey             string
}

type namedViewCaps struct {
	entity     string
	target     string
	direct     bool
	usesPanes  bool
	transcript bool
	aggregated bool
	states     []pickerview.StatePreset
	panes      []pickerview.PanesPreset
	filters    []pickerview.FilterPreset
	groups     []pickerview.GroupPreset
}

func normalizeNamedViewHost(raw string) string {
	h := strings.TrimSpace(raw)
	if strings.EqualFold(h, "local") {
		return "local"
	}
	return h
}

func namedViewPresetTarget(entity string) (target string, direct bool) {
	switch entity {
	case axql.EntitySessions:
		return pickerview.TargetSessions, true
	case axql.EntityLocations:
		return pickerview.TargetLocations, true
	case axql.EntityHosts:
		return pickerview.TargetHosts, true
	case axql.EntityPanes:
		return pickerview.TargetPanes, true
	case axql.EntityHostSummary:
		return pickerview.TargetHosts, false
	case axql.EntityLocationOccupancy:
		return pickerview.TargetLocations, false
	default:
		return "", false
	}
}

func namedViewEntityTitle(entity string) string {
	switch entity {
	case axql.EntitySessions:
		return "Session"
	case axql.EntityLocations, axql.EntityLocationOccupancy:
		return "Location"
	case axql.EntityHosts, axql.EntityHostSummary:
		return "Host"
	case axql.EntityPanes:
		return "Pane"
	default:
		return entity
	}
}

func viewQueryUsesPanes(reg *pickerview.Registry, vp pickerview.ViewPreset) bool {
	if vp.Entity == axql.EntityPanes {
		return true
	}
	if reg == nil {
		return false
	}
	q, err := axql.ParseReadOnlySelect(vp.Query, axql.ParseOptions{Limits: reg.Limits(), AllowLocalPanes: true})
	if err != nil {
		return false
	}
	return slices.Contains(q.Sources(), axql.EntityPanes)
}

func (p *picker) namedViewCaps(reg *pickerview.Registry, vp pickerview.ViewPreset) namedViewCaps {
	target, direct := namedViewPresetTarget(vp.Entity)
	usesPanes := viewQueryUsesPanes(reg, vp)
	caps := namedViewCaps{
		entity:     vp.Entity,
		target:     target,
		direct:     direct,
		usesPanes:  usesPanes,
		transcript: vp.RequiresTranscript,
		aggregated: vp.Aggregated,
	}
	if reg == nil || vp.RequiresTranscript || target == "" {
		return caps
	}
	parseOpts := axql.ParseOptions{Limits: reg.Limits(), AllowLocalPanes: true}

	for _, sp := range reg.States(target) {
		if sp.Where == "" || direct || axql.ValidatePredicate(vp.Entity, sp.Where, parseOpts) == nil {
			caps.states = append(caps.states, sp)
		}
	}
	if vp.Entity == axql.EntityPanes {
		for _, pn := range reg.Panes() {
			if pn.Disabled {
				continue
			}
			if pn.Where == "" || axql.ValidatePredicate(vp.Entity, pn.Where, parseOpts) == nil {
				caps.panes = append(caps.panes, pn)
			}
		}
	}
	for _, fp := range reg.Filters(target) {
		if direct || axql.ValidatePredicate(vp.Entity, fp.Where, parseOpts) == nil {
			caps.filters = append(caps.filters, fp)
		}
	}
	if !vp.Aggregated {
		for _, gp := range reg.Groups(target) {
			if len(gp.By) == 0 || direct {
				caps.groups = append(caps.groups, gp)
				continue
			}
			ok := true
			for _, expr := range gp.By {
				if _, err := axql.ValidateGroupExpr(vp.Entity, expr, parseOpts); err != nil {
					ok = false
					break
				}
			}
			if ok {
				caps.groups = append(caps.groups, gp)
			}
		}
	}
	return caps
}

func (p *picker) hasCustomHostDefaults() bool {
	pc := p.Config.Picker
	for _, s := range pc.States {
		if s.Target == config.PickerTargetHosts && s.Default && s.IsEnabled() {
			return true
		}
	}
	for _, f := range pc.Filters {
		if f.Target == config.PickerTargetHosts && f.Default && f.IsEnabled() {
			return true
		}
	}
	for _, g := range pc.Groups {
		if g.Target == config.PickerTargetHosts && g.Default && g.IsEnabled() {
			return true
		}
	}
	return false
}

func (p *picker) defaultControlsForNamedView(reg *pickerview.Registry, vp pickerview.ViewPreset) namedViewControls {
	controls := namedViewControls{
		host: normalizeNamedViewHost(p.hostFilter),
	}
	if reg == nil || vp.RequiresTranscript {
		return controls
	}
	if vp.Entity != axql.EntityHosts && vp.Entity != axql.EntityHostSummary {
		return controls
	}
	if !p.hasCustomHostDefaults() {
		return controls
	}
	caps := p.namedViewCaps(reg, vp)
	if sp, ok := reg.DefaultState(pickerview.TargetHosts); ok && sp.Where != "" {
		if slices.ContainsFunc(caps.states, func(c pickerview.StatePreset) bool { return c.ID == sp.ID }) {
			controls.stateID = sp.ID
		}
	}
	for _, fid := range reg.DefaultFilters(pickerview.TargetHosts) {
		if slices.ContainsFunc(caps.filters, func(c pickerview.FilterPreset) bool { return c.ID == fid }) {
			controls.filterIDs = append(controls.filterIDs, fid)
		}
	}
	if !vp.Aggregated {
		if gp, ok := reg.DefaultGroup(pickerview.TargetHosts); ok && len(gp.By) > 0 {
			if slices.ContainsFunc(caps.groups, func(c pickerview.GroupPreset) bool { return c.ID == gp.ID }) {
				controls.groupID = gp.ID
			}
		}
	}
	return controls
}

func (p *picker) initialControlsForNamedView(reg *pickerview.Registry, vp pickerview.ViewPreset) namedViewControls {
	if saved, ok := p.axql.namedViewPrefs[vp.ID]; ok {
		cp := saved.clone()
		// Always initialize fresh view activation from the picker's current
		// hostFilter so switching views never silently broadens past an active
		// host filter; users can explicitly override host scope via f in result mode.
		cp.host = normalizeNamedViewHost(p.hostFilter)
		return cp
	}
	return p.defaultControlsForNamedView(reg, vp)
}

func (p *picker) namedViewHostChoices(transcript bool) []string {
	seen := map[string]bool{"local": true}
	var peers []string
	add := func(name string) {
		h := normalizeNamedViewHost(name)
		if h == "" || seen[h] {
			return
		}
		seen[h] = true
		peers = append(peers, h)
	}
	for _, h := range p.Hosts {
		add(h.Name)
	}
	for _, h := range p.Config.Hosts {
		add(h.Name)
	}
	for i := range p.Sessions {
		if p.Sessions[i].Host != "" {
			add(p.Sessions[i].Host)
		}
	}
	for _, rec := range p.locations.remoteRecords {
		if rec.Host != "" {
			add(rec.Host)
		}
	}
	slices.Sort(peers)
	if transcript {
		// Transcript queries execute on a single explicit host (local or one peer),
		// never as a cross-host "All hosts" fan-out.
		out := make([]string, 0, len(peers)+1)
		out = append(out, "local")
		out = append(out, peers...)
		return out
	}
	out := make([]string, 0, len(peers)+2)
	out = append(out, "", "local")
	out = append(out, peers...)
	return out
}

func (p *picker) isKnownNamedViewHost(host string) bool {
	if host == "" || host == "local" {
		return true
	}
	return slices.Contains(p.namedViewHostChoices(false), host)
}

func (p *picker) validateNamedViewHost(vp pickerview.ViewPreset, usesPanes bool, rawHost string) (host string, localOnly bool, err error) {
	host = normalizeNamedViewHost(rawHost)
	if usesPanes {
		if host != "" && host != "local" {
			return "", false, fmt.Errorf("%w: picker-local panes views only support local scope (cannot target remote host %q)", pickerview.ErrInvalidScope, host)
		}
		return "local", true, nil
	}
	if vp.RequiresTranscript {
		// Service.AXQL executes transcript queries on local or one explicit peer.
		// Never display or send an ambiguous "All hosts" scope for transcripts.
		if host == "" || host == "local" {
			return "local", true, nil
		}
		return host, false, nil
	}
	if host == "" {
		return "", false, nil
	}
	if host == "local" {
		return "local", true, nil
	}
	if !p.isKnownNamedViewHost(host) {
		return "", false, fmt.Errorf("%w: unknown host %q", pickerview.ErrInvalidScope, host)
	}
	return host, false, nil
}

func (p *picker) compileNamedViewPlan(reg *pickerview.Registry, vp pickerview.ViewPreset, controls namedViewControls) (*pickerview.CompiledPlan, namedViewMeta, error) {
	if reg == nil {
		return nil, namedViewMeta{}, fmt.Errorf("%w: picker presets registry is unavailable", pickerview.ErrInvalidPreset)
	}
	if vp.RequiresTranscript {
		return nil, namedViewMeta{}, fmt.Errorf("%w: view %q references transcript data; run via authorized Service.AXQL", pickerview.ErrTranscriptDisallowed, vp.ID)
	}

	target, direct := namedViewPresetTarget(vp.Entity)
	usesPanes := viewQueryUsesPanes(reg, vp)
	parseOpts := axql.ParseOptions{Limits: reg.Limits(), AllowLocalPanes: true}

	meta := namedViewMeta{
		viewID:    vp.ID,
		label:     vp.Label,
		entity:    vp.Entity,
		usesPanes: usesPanes,
		muxFilter: p.locations.muxFilter,
		controls:  controls.clone(),
	}

	var (
		extraWhere   []axql.PredicateGroup
		directFilter []string
		groupID      string
		groupExprs   []string
	)

	// 1. Validate optional entity State preset.
	if controls.stateID != "" {
		if target == "" {
			return nil, namedViewMeta{}, fmt.Errorf("%w: state preset %q is not supported for entity %q", pickerview.ErrInvalidPreset, controls.stateID, vp.Entity)
		}
		sp, ok := reg.State(target, controls.stateID)
		if !ok {
			return nil, namedViewMeta{}, fmt.Errorf("%w: unknown or disabled state %q for target %q", pickerview.ErrInvalidPreset, controls.stateID, target)
		}
		if sp.Where != "" {
			if err := axql.ValidatePredicate(vp.Entity, sp.Where, parseOpts); err != nil {
				return nil, namedViewMeta{}, fmt.Errorf("%w: state %q cannot be applied to %q: %v", pickerview.ErrInvalidPreset, sp.ID, vp.Entity, err)
			}
			extraWhere = append(extraWhere, axql.PredicateGroup{
				Label:      "state:" + sp.ID,
				Predicates: []string{sp.Where},
			})
			meta.stateLabel = sp.Label
			meta.hasWhereRefinements = true
		} else {
			meta.controls.stateID = ""
		}
	}

	// 2. Validate optional Panes preset (panes-rooted views only).
	if controls.panesID != "" {
		if vp.Entity != axql.EntityPanes {
			return nil, namedViewMeta{}, fmt.Errorf("%w: panes preset %q is only valid for panes views (got %q)", pickerview.ErrInvalidPreset, controls.panesID, vp.Entity)
		}
		pn, ok := reg.PanesPreset(controls.panesID)
		if !ok {
			return nil, namedViewMeta{}, fmt.Errorf("%w: unknown or disabled panes preset %q", pickerview.ErrInvalidPreset, controls.panesID)
		}
		if pn.Disabled {
			return nil, namedViewMeta{}, fmt.Errorf("%w: panes preset %q cannot be combined with a panes view", pickerview.ErrInvalidPreset, pn.ID)
		}
		if pn.Where != "" {
			if err := axql.ValidatePredicate(vp.Entity, pn.Where, parseOpts); err != nil {
				return nil, namedViewMeta{}, fmt.Errorf("%w: panes preset %q cannot be applied to %q: %v", pickerview.ErrInvalidPreset, pn.ID, vp.Entity, err)
			}
			extraWhere = append(extraWhere, axql.PredicateGroup{
				Label:      "panes:" + pn.ID,
				Predicates: []string{pn.Where},
			})
			meta.panesLabel = pn.Label
			meta.hasWhereRefinements = true
		}
	}

	// 3. Validate active Filters (OR within shared Set, AND across distinct sets).
	var normFilters []string
	if len(controls.filterIDs) > 0 {
		if target == "" {
			return nil, namedViewMeta{}, fmt.Errorf("%w: filters are not supported for entity %q", pickerview.ErrInvalidPreset, vp.Entity)
		}
		seen := map[string]bool{}
		setIdx := map[string]int{}
		var derivedGroups []axql.PredicateGroup
		for _, rawID := range controls.filterIDs {
			id := strings.TrimSpace(rawID)
			if id == "" || seen[id] {
				continue
			}
			fp, ok := reg.Filter(target, id)
			if !ok {
				return nil, namedViewMeta{}, fmt.Errorf("%w: unknown or disabled filter %q for target %q", pickerview.ErrInvalidPreset, id, target)
			}
			if !direct {
				if err := axql.ValidatePredicate(vp.Entity, fp.Where, parseOpts); err != nil {
					return nil, namedViewMeta{}, fmt.Errorf("%w: filter %q cannot be applied to %q: %v", pickerview.ErrInvalidPreset, fp.ID, vp.Entity, err)
				}
				if fp.Set != "" {
					if idx, exists := setIdx[fp.Set]; exists {
						derivedGroups[idx].Predicates = append(derivedGroups[idx].Predicates, fp.Where)
					} else {
						setIdx[fp.Set] = len(derivedGroups)
						derivedGroups = append(derivedGroups, axql.PredicateGroup{
							Label:      "filter_set:" + fp.Set,
							Predicates: []string{fp.Where},
						})
					}
				} else {
					derivedGroups = append(derivedGroups, axql.PredicateGroup{
						Label:      "filter:" + fp.ID,
						Predicates: []string{fp.Where},
					})
				}
			} else {
				directFilter = append(directFilter, fp.ID)
			}
			seen[id] = true
			normFilters = append(normFilters, fp.ID)
			meta.filterLabels = append(meta.filterLabels, fp.Label)
			meta.hasWhereRefinements = true
		}
		extraWhere = append(extraWhere, derivedGroups...)
	}
	meta.controls.filterIDs = normFilters

	// 4. Validate optional per-row scalar Grouping preset.
	if controls.groupID != "" && controls.groupID != pickerview.GroupNone {
		if vp.Aggregated {
			return nil, namedViewMeta{}, fmt.Errorf("%w: cannot apply per-row grouping %q to aggregated view %q", pickerview.ErrInvalidPreset, controls.groupID, vp.ID)
		}
		if target == "" {
			return nil, namedViewMeta{}, fmt.Errorf("%w: grouping %q is not supported for entity %q", pickerview.ErrInvalidPreset, controls.groupID, vp.Entity)
		}
		gp, ok := reg.Group(target, controls.groupID)
		if !ok {
			return nil, namedViewMeta{}, fmt.Errorf("%w: unknown or disabled group %q for target %q", pickerview.ErrInvalidPreset, controls.groupID, target)
		}
		if len(gp.By) > 0 {
			if direct {
				groupID = gp.ID
			} else {
				for _, expr := range gp.By {
					if _, err := axql.ValidateGroupExpr(vp.Entity, expr, parseOpts); err != nil {
						return nil, namedViewMeta{}, fmt.Errorf("%w: group %q cannot be applied to %q: %v", pickerview.ErrInvalidPreset, gp.ID, vp.Entity, err)
					}
				}
				groupExprs = slices.Clone(gp.By)
			}
			meta.groupLabel = gp.Label
		} else {
			meta.controls.groupID = ""
		}
	} else {
		meta.controls.groupID = ""
	}
	meta.hasAnyRefinements = meta.hasWhereRefinements || meta.groupLabel != ""

	sortedFilters := slices.Clone(normFilters)
	slices.Sort(sortedFilters)
	planKey := strings.Join([]string{
		vp.ID,
		meta.controls.stateID,
		meta.controls.panesID,
		strings.Join(sortedFilters, ","),
		meta.controls.groupID,
	}, "\x00")
	meta.planKey = planKey

	if p.axql.namedPlansReg != reg {
		p.axql.namedPlansReg = reg
		p.axql.namedPlans = map[string]*pickerview.CompiledPlan{}
	}
	if cached, ok := p.axql.namedPlans[planKey]; ok {
		meta.usesClock = cached.UsesClock
		return cached, meta, nil
	}

	plan, err := reg.CompilePlan(pickerview.PlanSpec{
		ViewID:     vp.ID,
		FilterIDs:  directFilter,
		ExtraWhere: extraWhere,
		GroupID:    groupID,
		GroupExprs: groupExprs,
	})
	if err != nil {
		return nil, namedViewMeta{}, err
	}
	if p.axql.namedPlans == nil {
		p.axql.namedPlans = map[string]*pickerview.CompiledPlan{}
	}
	p.axql.namedPlans[planKey] = plan
	p.axql.namedPlanCompiles++
	meta.usesClock = plan.UsesClock
	return plan, meta, nil
}

// namedViewSnapshot returns an immutable LiveSnapshot scoped strictly to
// (host, p.locations.muxFilter, localOnly). It reuses p.liveSnapshot() when
// scope matches and builds from presets.go's shared liveSnapshotInput helper
// when scope differs, never mutating p.hostFilter or p.presets's cached state.
// When freshClock is true (for clock-relative queries like AGO/NOW), any cached
// snapshot whose pinned timestamp differs from p.presetNow() is invalidated.
func (p *picker) namedViewSnapshot(host string, localOnly, freshClock bool) (*pickerview.LiveSnapshot, error) {
	host = normalizeNamedViewHost(host)
	if localOnly {
		if host != "" && host != "local" {
			return nil, fmt.Errorf("%w: cannot target remote host %q in local-only mode", pickerview.ErrInvalidScope, host)
		}
		host = "local"
	}
	now := p.presetNow()
	if (!localOnly && host == normalizeNamedViewHost(p.hostFilter)) ||
		(localOnly && normalizeNamedViewHost(p.hostFilter) == "local") {
		if freshClock && p.presets.snap != nil && !p.presets.snap.Now().Equal(now) {
			p.invalidatePresetSnapshot()
		}
		return p.liveSnapshot()
	}

	fp := p.presetSnapshotFingerprint()
	muxFilter := p.locations.muxFilter
	if p.axql.namedSnap != nil &&
		p.axql.namedSnapFP == fp &&
		p.axql.namedSnapHost == host &&
		p.axql.namedSnapMux == muxFilter &&
		p.axql.namedSnapLocalOnly == localOnly &&
		(!freshClock || p.axql.namedSnap.Now().Equal(now)) {
		return p.axql.namedSnap, nil
	}

	snap, err := pickerview.BuildSnapshot(p.liveSnapshotInput(pickerview.Scope{
		Host:      host,
		Mux:       muxFilter,
		LocalOnly: localOnly,
	}))
	if err != nil {
		return nil, err
	}
	p.axql.namedSnap = snap
	p.axql.namedSnapFP = fp
	p.axql.namedSnapHost = host
	p.axql.namedSnapMux = muxFilter
	p.axql.namedSnapLocalOnly = localOnly
	p.presets.lastClockRefresh = snap.Now()
	return snap, nil
}

func evalResultToAXQLResultSet(res *pickerview.EvalResult, plan *pickerview.CompiledPlan, vp pickerview.ViewPreset, meta namedViewMeta) (axqlResultSet, error) {
	if res == nil || plan == nil || plan.Query == nil {
		return axqlResultSet{}, errors.New("named view evaluation produced no result")
	}

	orderedRows := res.Rows
	grouped := plan.GroupDimensions > 0 && len(orderedRows) > 0
	if grouped {
		// Stably bucket detail rows by composite GroupTuple.Key while preserving
		// first-seen bucket order and SELECT ORDER BY order inside each bucket.
		type groupBucket struct {
			rows []pickerview.MatchedRow
		}
		bucketIdx := map[string]int{}
		var buckets []groupBucket
		for _, r := range orderedRows {
			idx, ok := bucketIdx[r.Group.Key]
			if !ok {
				idx = len(buckets)
				bucketIdx[r.Group.Key] = idx
				buckets = append(buckets, groupBucket{})
			}
			buckets[idx].rows = append(buckets[idx].rows, r)
		}
		reordered := make([]pickerview.MatchedRow, 0, len(orderedRows))
		for _, b := range buckets {
			reordered = append(reordered, b.rows...)
		}
		orderedRows = reordered
	}

	cols := make([]string, len(res.Columns))
	colTypes := make([]string, len(res.Columns))
	for i, c := range res.Columns {
		cols[i] = c.Name
		colTypes[i] = string(c.Type)
	}

	rows := make([][]any, len(orderedRows))
	keys := make([]string, len(orderedRows))
	seenKeys := make(map[string]bool, len(orderedRows))
	wantSessionKeys := !res.Aggregated && axql.HasSessionOwner(res.Entity) && len(orderedRows) > 0
	var sessionKeys []string
	if wantSessionKeys {
		sessionKeys = make([]string, len(orderedRows))
	}
	var verifiedHosts map[string]bool
	var rowGroups []pickerview.GroupTuple
	if grouped {
		rowGroups = make([]pickerview.GroupTuple, len(orderedRows))
	}

	for i, r := range orderedRows {
		if len(r.Values) == len(cols) {
			rows[i] = slices.Clone(r.Values)
		} else {
			padded := make([]any, len(cols))
			copy(padded, r.Values)
			rows[i] = padded
		}
		rk := r.SourceKey
		if !validAXQLKey(rk) || seenKeys[rk] {
			rk = "row:" + strconv.Itoa(i)
		}
		seenKeys[rk] = true
		keys[i] = rk
		if h := r.Host; h != nil && h.Configured && h.Status == "online" && h.AXQLKey == rk {
			if verifiedHosts == nil {
				verifiedHosts = make(map[string]bool)
			}
			verifiedHosts[rk] = true
		}

		if wantSessionKeys {
			if !validAXQLKey(r.SessionKey) {
				return axqlResultSet{}, fmt.Errorf("named view %q produced row %d without a valid Session key", vp.ID, i+1)
			}
			sessionKeys[i] = r.SessionKey
		}
		if grouped {
			rowGroups[i] = r.Group
		}
	}

	resp := service.AXQLResponse{
		Kind:          string(axql.StmtSelect),
		Entity:        res.Entity,
		Host:          meta.controls.host,
		Aggregated:    res.Aggregated,
		Columns:       cols,
		ColumnTypes:   colTypes,
		Rows:          rows,
		Keys:          keys,
		SessionKeys:   sessionKeys,
		VerifiedHosts: verifiedHosts,
		Total:         res.TotalMatched,
		ReadOnly:      true,
		SnapshotAt:    res.Now,
	}

	metaCopy := meta
	rs := axqlResultSet{
		stmtIndex:  0,
		stmtTotal:  1,
		stmt:       axql.StatementSlice{Text: vp.Query},
		host:       meta.controls.host,
		sources:    slices.Clone(plan.Query.Sources()),
		aggregated: res.Aggregated,
		transcript: false,
		named:      &metaCopy,
		pages:      []service.AXQLResponse{resp},
		pageIdx:    0,
	}
	if grouped {
		rs.pageGroups = [][]pickerview.GroupTuple{rowGroups}
	}
	return rs, nil
}

func (p *picker) recordNamedViewError(err error) {
	if err == nil {
		return
	}
	msg := sanitizeAXQLDisplay(err.Error())
	p.axql.errText = msg
	p.axql.errHint = ""
	p.axql.ed.errSpan = nil
	if !p.axqlResultsActive() && !p.axql.open {
		p.notice = msg
	}
}

// isTypedInputModeSwitch reports whether e genuinely switches AXQL results mode
// into the inline editor's INSERT typing mode so subsequent buffered input is
// preserved as real typing rather than discarded as stale transition input.
func (p *picker) isTypedInputModeSwitch(e ev) bool {
	if p.AXQL == nil {
		return false
	}
	if key := evToKey(e); key != "" {
		switch p.km.Lookup(key) {
		case keys.Query:
			return false
		case keys.Filters, keys.Layout, keys.Locations, keys.FocusLocations, keys.Help,
			keys.PreviewDown, keys.PreviewUp, keys.PreviewHalfDown, keys.PreviewHalfUp,
			keys.PreviewTop, keys.PreviewBottom:
			return false
		}
	}
	return e.t == evTab || (e.t == evRune && (e.r == 'i' || e.r == '/'))
}

func (p *picker) discardNamedViewTransitionInputs(drainScreen bool) {
	p.cancelMouse()
	p.discardAXQLInputs(drainScreen, true)
}

func (p *picker) failNamedView(err error, drainScreen bool) {
	p.discardNamedViewTransitionInputs(drainScreen)
	p.recordNamedViewError(err)
}

func (p *picker) applyNamedViewExecMsg(msg axqlExecMsg) {
	p.applyNamedViewResult(msg, true)
}

func (p *picker) applyNamedViewResult(msg axqlExecMsg, drainScreen bool) {
	if msg.err != nil {
		p.failNamedView(msg.err, drainScreen)
		return
	}
	p.discardNamedViewTransitionInputs(drainScreen)
	if msg.rs.named != nil {
		if p.axql.namedViewPrefs == nil {
			p.axql.namedViewPrefs = map[string]namedViewControls{}
		}
		p.axql.namedViewPrefs[msg.rs.named.viewID] = msg.rs.named.controls.clone()
	}
	p.enterAXQLMode()
	p.axql.clearQueue()
	p.axql.results = []axqlResultSet{msg.rs}
	p.axql.resultIdx = 0
	p.axql.errText, p.axql.errHint, p.axql.notice = "", "", ""
	p.axql.ed.errSpan = nil
	p.setAXQLFocus(false)
	p.locations.focused = false
	p.previewFocused = false
	p.syncAXQLPreview()
}

// activateNamedView activates an enabled named read-only SELECT view in the
// shared typed grid without touching the user's inline Q draft.
func (p *picker) activateNamedView(viewID string, explicitUser bool) bool {
	reg := p.ensurePresets()
	if reg == nil {
		p.failNamedView(errors.New(cmp.Or(p.presets.regErr, "picker presets unavailable")), true)
		return false
	}
	vp, ok := reg.View(viewID)
	if !ok {
		p.failNamedView(fmt.Errorf("%w: unknown or disabled view %q", pickerview.ErrInvalidPreset, viewID), true)
		return false
	}
	controls := p.initialControlsForNamedView(reg, vp)
	return p.activateNamedViewWithControls(vp.ID, controls, explicitUser, false)
}

func (p *picker) activateNamedViewWithControls(viewID string, controls namedViewControls, explicitUser, syncOnly bool) bool {
	drainOnSync := !syncOnly
	reg := p.ensurePresets()
	if reg == nil {
		p.failNamedView(errors.New(cmp.Or(p.presets.regErr, "picker presets unavailable")), drainOnSync)
		return false
	}
	vp, ok := reg.View(viewID)
	if !ok {
		p.failNamedView(fmt.Errorf("%w: unknown or disabled view %q", pickerview.ErrInvalidPreset, viewID), drainOnSync)
		return false
	}

	usesPanes := viewQueryUsesPanes(reg, vp)
	normHost, localOnly, err := p.validateNamedViewHost(vp, usesPanes, controls.host)
	if err != nil {
		p.failNamedView(err, drainOnSync)
		return false
	}
	controls.host = normHost

	// Transcript-backed views require explicit user activation and authorized
	// Service.AXQL execution — never auto-run on startup, never run on LiveSnapshot.
	if vp.RequiresTranscript {
		if !explicitUser {
			p.notice = fmt.Sprintf("Default view %q uses transcript history — open via f -> AXQL views to run", sanitizeAXQLDisplay(vp.Label))
			return false
		}
		if controls.hasAnyRefinements() {
			p.failNamedView(fmt.Errorf("%w: filters, states, and per-row grouping are not supported on transcript view %q", pickerview.ErrInvalidPreset, vp.ID), drainOnSync)
			return false
		}
		if p.AXQL == nil {
			p.failNamedView(fmt.Errorf("AXQL query service is unavailable for transcript view %q", vp.ID), drainOnSync)
			return false
		}
		q, err := axql.ParseReadOnlySelect(vp.Query, axql.ParseOptions{Limits: reg.Limits()})
		if err != nil {
			p.failNamedView(err, drainOnSync)
			return false
		}

		meta := namedViewMeta{
			viewID:     vp.ID,
			label:      vp.Label,
			entity:     vp.Entity,
			transcript: true,
			controls:   controls.clone(),
			usesClock:  q.UsesClock(),
		}
		pageSize := p.axqlQueryPageSize()
		axqlFn := p.AXQL
		sources := slices.Clone(q.Sources())
		queryAgg := q.Aggregated()
		stmt := axql.StatementSlice{Text: vp.Query}

		p.axql.errText, p.axql.errHint, p.axql.notice = "", "", ""
		p.cancelMouse()
		p.lastClickKey = ""
		if p.axql.inFlight && p.axql.inFlightCancel != nil {
			p.axql.inFlightCancel()
		}
		p.startAXQLAsync(axqlOpNamedView, axqlBusyLabel(true, 0, 1), nil, p.axqlStatementTimeoutDur(true), func(ctx context.Context) axqlExecMsg {
			req := pickerAXQLRequest(vp.Query, normHost)
			req.PageSize = pageSize
			resp, execErr := axqlFn(ctx, req, false)
			if execErr != nil {
				return axqlExecMsg{stmt: stmt, err: execErr}
			}
			if resp.Entity != vp.Entity {
				return axqlExecMsg{stmt: stmt, err: fmt.Errorf("unexpected AXQL source for view %q", vp.ID)}
			}
			agg := queryAgg || resp.Aggregated
			if valErr := validateAXQLSelectPage(resp, resp, true, agg, 0, nil); valErr != nil {
				return axqlExecMsg{stmt: stmt, err: valErr}
			}
			metaCopy := meta
			rs := axqlResultSet{
				stmtIndex:  0,
				stmtTotal:  1,
				stmt:       stmt,
				host:       normHost,
				pageSize:   cmp.Or(resp.PageSize, pageSize),
				sources:    sources,
				aggregated: agg,
				transcript: true,
				named:      &metaCopy,
				pages:      []service.AXQLResponse{resp},
				pageIdx:    0,
			}
			return axqlExecMsg{stmt: stmt, rs: rs}
		})
		return p.axql.errText == ""
	}

	p.cancelMouse()
	p.lastClickKey = ""

	// Non-transcript views reuse compiled plans over immutable scoped snapshots
	// built from the picker's current authorized results (plus local panes).
	plan, meta, err := p.compileNamedViewPlan(reg, vp, controls)
	if err != nil {
		p.failNamedView(err, drainOnSync)
		return false
	}
	snap, err := p.namedViewSnapshot(normHost, localOnly, plan.UsesClock)
	if err != nil {
		p.failNamedView(err, drainOnSync)
		return false
	}

	evalWork := func(ctx context.Context) axqlExecMsg {
		res, evalErr := snap.Eval(ctx, plan)
		if evalErr != nil {
			return axqlExecMsg{err: evalErr}
		}
		rs, convErr := evalResultToAXQLResultSet(res, plan, vp, meta)
		if convErr != nil {
			return axqlExecMsg{err: convErr}
		}
		return axqlExecMsg{rs: rs}
	}

	p.axql.errText, p.axql.errHint, p.axql.notice = "", "", ""
	if syncOnly || p.axqlExecReady == nil {
		ctx, cancel := p.newAXQLActionContext(p.axqlStatementTimeoutDur(false))
		defer cancel()
		msg := evalWork(ctx)
		msg.op = axqlOpNamedView
		p.applyNamedViewResult(msg, drainOnSync)
		return msg.err == nil
	}

	label := "Loading view " + sanitizeAXQLDisplay(vp.Label) + "…"
	if p.axql.inFlight && p.axql.inFlightCancel != nil {
		p.axql.inFlightCancel()
	}
	p.startAXQLAsync(axqlOpNamedView, label, nil, p.axqlStatementTimeoutDur(false), evalWork)
	return true
}

func (p *picker) refreshNamedView(rs *axqlResultSet) {
	if rs == nil || rs.named == nil {
		return
	}
	if !rs.named.transcript {
		p.invalidatePresetSnapshot()
	}
	p.activateNamedViewWithControls(rs.named.viewID, rs.named.controls.clone(), true, false)
}

func (p *picker) clearNamedViewRefinements() bool {
	rs := p.axql.activeResult()
	if rs == nil || rs.named == nil || !rs.named.hasAnyRefinements {
		return false
	}
	next := namedViewControls{
		host: rs.named.controls.host,
	}
	return p.activateNamedViewWithControls(rs.named.viewID, next, true, true)
}

// startDefaultPickerView activates the configured read-only default named view
// once at picker startup. Transcript-backed default views are never auto-run on
// startup and instead leave the picker ready with an explicit notice.
func (p *picker) startDefaultPickerView() {
	reg := p.ensurePresets()
	if reg == nil {
		if p.presets.regErr != "" {
			p.notice = "Picker presets: " + p.presets.regErr
		}
		return
	}
	vp, ok := reg.DefaultView()
	if !ok {
		return
	}
	if p.axql.open || p.axqlResultsActive() {
		return
	}
	if vp.RequiresTranscript {
		p.notice = fmt.Sprintf("Default view %q uses transcript history — open via f -> AXQL views to run", sanitizeAXQLDisplay(vp.Label))
		return
	}
	p.activateNamedView(vp.ID, false)
}

// openNamedPickerViews opens a read-only selector listing enabled built-in and
// configured [[picker.view]] SELECT views and activates the chosen view in the
// shared typed grid without disturbing any unfinished Q editor draft.
func (p *picker) openNamedPickerViews() {
	reg := p.ensurePresets()
	if reg == nil {
		p.notice = "Picker presets: " + cmp.Or(p.presets.regErr, "unavailable")
		return
	}
	views := reg.Views()
	if len(views) == 0 {
		p.flash("No AXQL views available")
		return
	}
	if p.sc == nil {
		return
	}

	activeID := ""
	if rs := p.axql.activeResult(); rs != nil && rs.named != nil {
		activeID = rs.named.viewID
	}

	type viewChoice struct {
		isBack bool
		vp     pickerview.ViewPreset
		detail string
	}
	choices := make([]viewChoice, 0, len(views)+1)
	initialCursor := 0
	for i, vp := range views {
		if vp.ID == activeID {
			initialCursor = i
		}
		var tags []string
		tags = append(tags, sanitizeAXQLDisplay(vp.Entity))
		if vp.RequiresTranscript {
			tags = append(tags, "transcript")
		}
		if vp.Aggregated {
			tags = append(tags, "grouped")
		}
		if vp.Default {
			tags = append(tags, "default")
		}
		choices = append(choices, viewChoice{
			vp:     vp,
			detail: strings.Join(tags, " · "),
		})
	}
	if p.axqlResultsActive() {
		choices = append(choices, viewChoice{isBack: true})
	}

	var chosen *viewChoice
	p.withSuspendedAXQLEditorModes(func() {
		menu := &menuState{
			cursor: initialCursor,
			controls: []menuControl{
				{"enter open", ev{t: evEnter}},
				{"Esc cancel", ev{t: evEsc}},
			},
		}
		defer menu.stopHold()

		for {
			height := menu.viewport(len(choices), max(1, p.sc.rows-10))
			title := view.ANSI("1;36", "AXQL Views")
			header := []string{title}

			width := 46
			end := min(len(choices), menu.top+height)
			for i := menu.top; i < end; i++ {
				ch := choices[i]
				if ch.isBack {
					width = max(width, view.Width("  ← Back to Sessions"))
					continue
				}
				rowPlain := "  (•) " + sanitizeAXQLDisplay(ch.vp.Label)
				if ch.detail != "" {
					rowPlain += " (" + ch.detail + ")"
				}
				width = max(width, view.Width(rowPlain))
			}
			if p.sc.cols > 8 {
				width = min(width, p.sc.cols-6)
			}

			body := make([]string, 0, end-menu.top)
			for i := menu.top; i < end; i++ {
				ch := choices[i]
				if ch.isBack {
					row := "  ← Back to Sessions"
					if i == menu.cursor {
						body = append(body, view.HighlightRow("› ← Back to Sessions", width, true))
					} else {
						body = append(body, view.ANSI(axqlMutedStyle, row))
					}
					continue
				}
				mark := "( )"
				if ch.vp.ID == activeID {
					mark = "(•)"
				}
				lbl := sanitizeAXQLDisplay(ch.vp.Label)
				if i == menu.cursor {
					row := "› " + mark + " " + lbl
					if ch.detail != "" {
						row += " (" + ch.detail + ")"
					}
					body = append(body, view.HighlightRow(row, width, true))
				} else {
					row := "  " + mark + " " + lbl
					if ch.detail != "" {
						row += " " + view.ANSI("2", "("+ch.detail+")")
					}
					body = append(body, row)
				}
			}

			p.sc.render(p.overlay(menu.box(p.sc, width, header, body)))
			e, handled := menu.next(p.sc, len(choices), true, ev{t: evEnter})
			if handled {
				continue
			}
			switch e.t {
			case evEsc, evCtrlC:
				return
			case evEnter:
				cp := choices[menu.cursor]
				chosen = &cp
				return
			case evRune:
				switch e.r {
				case ' ':
					cp := choices[menu.cursor]
					chosen = &cp
					return
				case 'q':
					return
				}
			}
		}
	})

	if chosen == nil {
		return
	}
	if chosen.isBack {
		p.dismissAXQLResults()
		return
	}
	p.activateNamedView(chosen.vp.ID, true)
}

type resultMenuKind uint8

const (
	rmSection resultMenuKind = iota
	rmNote
	rmSwitchViews
	rmBackToSessions
	rmClearRefinements
	rmHostScope
	rmEntityState
	rmPanesPreset
	rmEntityFilter
	rmEntityGroup
)

type resultMenuItem struct {
	kind   resultMenuKind
	id     string
	label  string
	detail string
}

func (p *picker) buildAXQLResultMenuItems(reg *pickerview.Registry, rs *axqlResultSet) []resultMenuItem {
	var items []resultMenuItem
	items = append(items,
		resultMenuItem{kind: rmSection, label: "Views"},
		resultMenuItem{kind: rmSwitchViews, label: "AXQL views…"},
	)

	if rs == nil || rs.named == nil || reg == nil {
		items = append(items, resultMenuItem{kind: rmBackToSessions, label: "Back to Sessions"})
		return items
	}

	vp, ok := reg.View(rs.named.viewID)
	if !ok {
		items = append(items, resultMenuItem{kind: rmBackToSessions, label: "Back to Sessions"})
		return items
	}
	caps := p.namedViewCaps(reg, vp)
	titlePrefix := namedViewEntityTitle(vp.Entity)

	if caps.usesPanes {
		items = append(items, resultMenuItem{kind: rmNote, label: "Host Scope: local only (panes)"})
	} else {
		hosts := p.namedViewHostChoices(caps.transcript)
		if len(hosts) > 1 {
			items = append(items, resultMenuItem{kind: rmSection, label: "Host Scope"})
			for _, h := range hosts {
				lbl := h
				if lbl == "" {
					lbl = "All hosts"
				}
				items = append(items, resultMenuItem{kind: rmHostScope, id: h, label: lbl})
			}
		} else if caps.transcript {
			items = append(items, resultMenuItem{kind: rmNote, label: "Host Scope: local only"})
		}
	}

	if caps.transcript {
		items = append(items, resultMenuItem{kind: rmNote, label: "Filters & grouping unavailable on transcript views"})
	} else {
		if len(caps.states) > 0 {
			items = append(items, resultMenuItem{kind: rmSection, label: titlePrefix + " State"})
			for _, sp := range caps.states {
				items = append(items, resultMenuItem{kind: rmEntityState, id: sp.ID, label: sp.Label})
			}
		}
		if len(caps.panes) > 0 {
			items = append(items, resultMenuItem{kind: rmSection, label: "Panes"})
			for _, pn := range caps.panes {
				items = append(items, resultMenuItem{kind: rmPanesPreset, id: pn.ID, label: pn.Label})
			}
		}
		if len(caps.filters) > 0 {
			items = append(items, resultMenuItem{kind: rmSection, label: titlePrefix + " Filters"})
			for _, fp := range caps.filters {
				detail := ""
				if fp.Set != "" {
					detail = "or:" + fp.Set
				}
				items = append(items, resultMenuItem{kind: rmEntityFilter, id: fp.ID, label: fp.Label, detail: detail})
			}
		}
		if caps.aggregated {
			items = append(items, resultMenuItem{kind: rmNote, label: "Grouping unavailable on aggregated view"})
		} else if len(caps.groups) > 0 {
			items = append(items, resultMenuItem{kind: rmSection, label: titlePrefix + " Group"})
			for _, gp := range caps.groups {
				items = append(items, resultMenuItem{kind: rmEntityGroup, id: gp.ID, label: gp.Label})
			}
		}
	}

	items = append(items, resultMenuItem{kind: rmSection, label: "Actions"})
	if rs.named.hasAnyRefinements {
		items = append(items, resultMenuItem{kind: rmClearRefinements, label: "Clear filters & grouping"})
	}
	items = append(items, resultMenuItem{kind: rmBackToSessions, label: "Back to Sessions"})
	return items
}

func (p *picker) resultMenuItemActive(it resultMenuItem) bool {
	rs := p.axql.activeResult()
	if rs == nil || rs.named == nil {
		return false
	}
	c := rs.named.controls
	switch it.kind {
	case rmHostScope:
		return c.host == it.id
	case rmEntityState:
		if c.stateID == "" {
			if reg := p.ensurePresets(); reg != nil {
				if target, _ := namedViewPresetTarget(rs.named.entity); target != "" {
					if sp, ok := reg.State(target, it.id); ok && sp.Where == "" {
						return true
					}
				}
			}
			return false
		}
		return c.stateID == it.id
	case rmPanesPreset:
		if c.panesID == "" {
			return it.id == pickerview.PanesOn
		}
		return c.panesID == it.id
	case rmEntityFilter:
		return slices.Contains(c.filterIDs, it.id)
	case rmEntityGroup:
		if c.groupID == "" {
			return it.id == pickerview.GroupNone
		}
		return c.groupID == it.id
	}
	return false
}

// openAXQLResultsMenu opens the result-mode f menu exposing view switching and
// all applicable host/state/panes/filter/group controls for the active view.
func (p *picker) openAXQLResultsMenu() {
	if p.sc == nil {
		return
	}
	reg := p.ensurePresets()
	if reg == nil && p.presets.regErr != "" {
		p.axql.errText = "Picker presets: " + p.presets.regErr
		return
	}

	var (
		launchViews     bool
		dismissResults  bool
		asyncTranscript *namedViewControls
		asyncViewID     string
	)

	p.withSuspendedAXQLEditorModes(func() {
		menu := &menuState{controls: []menuControl{
			{"space/enter apply", ev{t: evEnter}},
			{"c clear", ev{t: evRune, r: 'c'}},
			{"Esc done", ev{t: evEsc}},
		}}
		defer menu.stopHold()

		for {
			rs := p.axql.activeResult()
			items := p.buildAXQLResultMenuItems(reg, rs)
			selectable := make([]int, 0, len(items))
			for i, it := range items {
				if it.kind != rmSection && it.kind != rmNote {
					selectable = append(selectable, i)
				}
			}
			if len(selectable) == 0 {
				return
			}
			menu.cursor = clamp(menu.cursor, 0, len(selectable)-1)
			height := menu.viewport(len(selectable), max(1, p.sc.rows-10))
			p.sc.render(p.overlay(p.axqlResultMenuBox(rs, items, selectable, menu, height)))
			e, handled := menu.next(p.sc, len(selectable), true, ev{t: evEnter})
			if handled {
				continue
			}
			activateItem := func(it resultMenuItem) bool {
				switch it.kind {
				case rmSwitchViews:
					launchViews = true
					return true
				case rmBackToSessions:
					dismissResults = true
					return true
				case rmClearRefinements:
					p.clearNamedViewRefinements()
					return false
				default:
					if rs != nil && rs.named != nil && rs.named.transcript && it.kind == rmHostScope {
						next := rs.named.controls.clone()
						next.host = it.id
						asyncTranscript = &next
						asyncViewID = rs.named.viewID
						return true
					}
					p.applyResultMenuToggle(reg, rs, it)
					return false
				}
			}
			switch e.t {
			case evEsc, evCtrlC:
				return
			case evEnter:
				if activateItem(items[selectable[menu.cursor]]) {
					return
				}
			case evRune:
				switch e.r {
				case ' ':
					if activateItem(items[selectable[menu.cursor]]) {
						return
					}
				case 'c', 'x':
					p.clearNamedViewRefinements()
				case 'q':
					return
				}
			}
		}
	})

	switch {
	case launchViews:
		p.openNamedPickerViews()
	case dismissResults:
		p.dismissAXQLResults()
	case asyncTranscript != nil && asyncViewID != "":
		p.activateNamedViewWithControls(asyncViewID, *asyncTranscript, true, false)
	}
}

func (p *picker) applyResultMenuToggle(reg *pickerview.Registry, rs *axqlResultSet, it resultMenuItem) {
	if rs == nil || rs.named == nil || reg == nil {
		return
	}
	next := rs.named.controls.clone()
	switch it.kind {
	case rmHostScope:
		next.host = it.id
	case rmEntityState:
		if next.stateID == it.id {
			next.stateID = ""
		} else if target, _ := namedViewPresetTarget(rs.named.entity); target != "" {
			if sp, ok := reg.State(target, it.id); ok && sp.Where == "" {
				next.stateID = ""
			} else {
				next.stateID = it.id
			}
		} else {
			next.stateID = it.id
		}
	case rmPanesPreset:
		if next.panesID == it.id || it.id == pickerview.PanesOn {
			next.panesID = ""
		} else {
			next.panesID = it.id
		}
	case rmEntityFilter:
		if idx := slices.Index(next.filterIDs, it.id); idx >= 0 {
			next.filterIDs = slices.Delete(next.filterIDs, idx, idx+1)
		} else {
			next.filterIDs = append(next.filterIDs, it.id)
		}
	case rmEntityGroup:
		if it.id == pickerview.GroupNone || next.groupID == it.id {
			next.groupID = ""
		} else {
			next.groupID = it.id
		}
	default:
		return
	}
	p.activateNamedViewWithControls(rs.named.viewID, next, true, true)
}

func (p *picker) axqlResultMenuBox(rs *axqlResultSet, items []resultMenuItem, selectable []int, menu *menuState, height int) []string {
	titleText := "AXQL View Controls"
	if rs != nil && rs.named != nil {
		titleText = "View: " + sanitizeAXQLDisplay(rs.named.label)
	}
	title := view.ANSI("1;36", titleText)
	if rs != nil && rs.named != nil {
		var meta []string
		meta = append(meta, sanitizeAXQLDisplay(rs.named.entity))
		if rs.named.controls.host != "" {
			meta = append(meta, rs.named.controls.host)
		}
		if len(rs.named.filterLabels) > 0 {
			meta = append(meta, fmt.Sprintf("%d filter%s", len(rs.named.filterLabels), plural(len(rs.named.filterLabels))))
		}
		if rs.named.groupLabel != "" {
			meta = append(meta, "group:"+sanitizeAXQLDisplay(rs.named.groupLabel))
		}
		title += "  " + view.ANSI("2", strings.Join(meta, " · "))
	}
	header := []string{title}

	selectedItemIdx := -1
	if menu.cursor >= 0 && menu.cursor < len(selectable) {
		selectedItemIdx = selectable[menu.cursor]
	}

	maxRows := max(4, p.sc.rows-8)
	startSel := menu.top
	endSel := min(len(selectable), menu.top+height)

	itemMarker := func(it resultMenuItem) string {
		switch it.kind {
		case rmHostScope, rmEntityState, rmPanesPreset, rmEntityGroup:
			if p.resultMenuItemActive(it) {
				return "(•) "
			}
			return "( ) "
		case rmEntityFilter:
			if p.resultMenuItemActive(it) {
				return "[x] "
			}
			return "[ ] "
		default:
			return ""
		}
	}

	// Build display rows (section headers, notes, selectable items) for the
	// visible selectable window without duplicating earlier headers when scrolled.
	type visibleLine struct {
		itemIdx int
		sel     bool
	}
	buildVisible := func(fromSel int) ([]visibleLine, bool) {
		var vis []visibleLine
		lastSection := -1
		cursorShown := false
		for sIdx := fromSel; sIdx < endSel && len(vis) < maxRows; sIdx++ {
			idx := selectable[sIdx]
			if sIdx == fromSel {
				sec := -1
				for k := idx - 1; k >= 0; k-- {
					if items[k].kind == rmSection {
						sec = k
						break
					}
				}
				if sec >= 0 {
					lastSection = sec
					vis = append(vis, visibleLine{itemIdx: sec})
					for k := sec + 1; k < idx && len(vis) < maxRows; k++ {
						if items[k].kind == rmNote {
							vis = append(vis, visibleLine{itemIdx: k})
						}
					}
				} else {
					for k := 0; k < idx && len(vis) < maxRows; k++ {
						if items[k].kind == rmNote {
							vis = append(vis, visibleLine{itemIdx: k})
						}
					}
				}
			} else {
				prevSel := selectable[sIdx-1]
				for k := prevSel + 1; k < idx && len(vis) < maxRows; k++ {
					if items[k].kind == rmSection && k != lastSection {
						lastSection = k
						vis = append(vis, visibleLine{itemIdx: k})
					} else if items[k].kind == rmNote {
						vis = append(vis, visibleLine{itemIdx: k})
					}
				}
			}
			if len(vis) >= maxRows {
				break
			}
			if idx == selectedItemIdx {
				cursorShown = true
			}
			vis = append(vis, visibleLine{itemIdx: idx, sel: true})
		}
		return vis, cursorShown
	}

	vis, cursorShown := buildVisible(startSel)
	for !cursorShown && startSel < menu.cursor && startSel+1 < len(selectable) {
		startSel++
		endSel = min(len(selectable), startSel+height)
		vis, cursorShown = buildVisible(startSel)
	}

	width := max(46, view.Width(title))
	for _, vl := range vis {
		it := items[vl.itemIdx]
		switch it.kind {
		case rmSection:
			width = max(width, view.Width("── "+sanitizeAXQLDisplay(it.label)))
		case rmNote:
			width = max(width, view.Width("  "+sanitizeAXQLDisplay(it.label)))
		default:
			line := "  " + itemMarker(it) + sanitizeAXQLDisplay(it.label)
			if it.detail != "" {
				line += " (" + sanitizeAXQLDisplay(it.detail) + ")"
			}
			width = max(width, view.Width(line))
		}
	}
	if p.sc != nil && p.sc.cols > 8 {
		width = min(width, p.sc.cols-6)
	}

	body := make([]string, 0, len(vis))
	for _, vl := range vis {
		it := items[vl.itemIdx]
		switch it.kind {
		case rmSection:
			body = append(body, view.ANSI("2", view.Clip("── "+sanitizeAXQLDisplay(it.label), width)))
		case rmNote:
			body = append(body, view.ANSI("2", view.Clip("  "+sanitizeAXQLDisplay(it.label), width)))
		default:
			mark := itemMarker(it)
			lbl := sanitizeAXQLDisplay(it.label)
			det := sanitizeAXQLDisplay(it.detail)
			if vl.itemIdx == selectedItemIdx {
				row := "› " + mark + lbl
				if det != "" {
					row += " (" + det + ")"
				}
				body = append(body, view.HighlightRow(row, width, true))
			} else {
				row := "  " + mark + lbl
				if det != "" {
					row += " " + view.ANSI("2", "("+det+")")
				}
				body = append(body, row)
			}
		}
	}
	return menu.box(p.sc, width, header, body)
}

func (p *picker) namedViewSummaryLine(rs *axqlResultSet, resp service.AXQLResponse, prefix, entityLabel, rangeStr string, pageIdx int) string {
	nm := rs.named
	parts := []string{entityLabel}
	if nm.controls.host != "" {
		parts = append(parts, "host:"+sanitizeAXQLDisplay(nm.controls.host))
	}
	if nm.muxFilter != "" {
		parts = append(parts, "Client:"+sanitizeAXQLDisplay(nm.muxFilter))
	}
	if nm.stateLabel != "" {
		parts = append(parts, "state:"+sanitizeAXQLDisplay(nm.stateLabel))
	}
	if nm.panesLabel != "" {
		parts = append(parts, "panes:"+sanitizeAXQLDisplay(nm.panesLabel))
	}
	switch len(nm.filterLabels) {
	case 0:
	case 1:
		parts = append(parts, "filter:"+sanitizeAXQLDisplay(nm.filterLabels[0]))
	default:
		parts = append(parts, fmt.Sprintf("%d filters", len(nm.filterLabels)))
	}
	if nm.groupLabel != "" {
		parts = append(parts, "group:"+sanitizeAXQLDisplay(nm.groupLabel))
	}
	parts = append(parts, rangeStr)
	if len(rs.pages) > 1 || resp.NextCursor != "" {
		parts = append(parts, fmt.Sprintf("page %d", pageIdx+1))
	}
	return prefix + strings.Join(parts, " · ")
}
