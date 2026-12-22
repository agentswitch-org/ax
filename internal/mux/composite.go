package mux

import (
	"cmp"
	"fmt"
	"slices"
	"strings"
	"sync"

	"github.com/agentswitch-org/ax/internal/axlog"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/shell"
)

const compositeSep = "::"

// NewForConfig returns the Multiplexer configured by cfg. When cfg.Muxes lists
// two or more backends (or "auto"/"all", or cfg.Mux == "all"), it returns a
// composite multiplexer that aggregates live Targets across all active backends
// and routes actions to each Target's owning backend.
func NewForConfig(cfg config.Config) Multiplexer {
	if strings.EqualFold(strings.TrimSpace(cfg.Mux), "all") && len(cfg.Muxes) == 0 {
		return NewComposite(ExpandAutoMuxes([]string{"all"}))
	}
	if hasAutoMuxToken(cfg.Muxes) {
		return NewComposite(ExpandAutoMuxes(cfg.Muxes))
	}
	switch len(cfg.Muxes) {
	case 0:
		return New(cfg.Mux)
	case 1:
		return New(cfg.Muxes[0])
	default:
		return NewComposite(cfg.Muxes)
	}
}

// EffectiveMuxName returns the resolved multiplexer name for cfg, or
// "composite" when multiple backends are configured via cfg.Muxes or mux = "all".
func EffectiveMuxName(cfg config.Config) string {
	if strings.EqualFold(strings.TrimSpace(cfg.Mux), "all") && len(cfg.Muxes) == 0 {
		return "composite"
	}
	if hasAutoMuxToken(cfg.Muxes) {
		return "composite"
	}
	switch len(cfg.Muxes) {
	case 0:
		return EffectiveName(cfg.Mux)
	case 1:
		return EffectiveName(cfg.Muxes[0])
	default:
		return "composite"
	}
}

type compositeMember struct {
	name    string
	backend Multiplexer
}

type compositeMux struct {
	members []compositeMember

	mu           sync.RWMutex
	sessionOwner map[string]string
}

var (
	_ Multiplexer      = (*compositeMux)(nil)
	_ Inspector        = (*compositeMux)(nil)
	_ WindowActions    = (*compositeMux)(nil)
	_ AgentPlacer      = (*compositeMux)(nil)
	_ WindowRestorer   = (*compositeMux)(nil)
	_ PaneRestorer     = (*compositeMux)(nil)
	_ ScreenReader     = (*compositeMux)(nil)
	_ ScrollbackReader = (*compositeMux)(nil)
	_ VerifiedSender   = (*compositeMux)(nil)
	_ CheckedSender    = (*compositeMux)(nil)
	_ EndpointOpener   = (*compositeMux)(nil)
	_ locationManager  = (*compositeMux)(nil)
)

// NewComposite aggregates multiple named multiplexer backends (built-in or
// external plugins) under a single Multiplexer/Inspector facade.
func NewComposite(names []string) Multiplexer {
	expanded := names
	if hasAutoMuxToken(names) {
		expanded = ExpandAutoMuxes(names)
	}
	var members []compositeMember
	seen := map[string]bool{}
	for _, raw := range expanded {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			continue
		}
		eff := EffectiveName(raw)
		if eff == "none" || seen[eff] {
			continue
		}
		seen[eff] = true
		members = append(members, compositeMember{
			name:    eff,
			backend: probeBackend(eff),
		})
	}
	if len(members) == 0 {
		return none{}
	}
	if len(members) == 1 {
		return members[0].backend
	}
	return &compositeMux{
		members:      members,
		sessionOwner: map[string]string{},
	}
}

func newCompositeMembers(members []compositeMember) *compositeMux {
	return &compositeMux{
		members:      members,
		sessionOwner: map[string]string{},
	}
}

func wrapComposite(owner, raw string) string {
	if raw == "" {
		return ""
	}
	return owner + compositeSep + raw
}

func unwrapComposite(value string) (owner, raw string, ok bool) {
	owner, raw, ok = strings.Cut(value, compositeSep)
	if !ok || owner == "" {
		return "", value, false
	}
	return owner, raw, true
}

func wrapCompositeLocation(owner string, loc Location) Location {
	loc.Instance = owner + compositeSep + loc.Instance
	return loc
}

func wrapCompositePane(owner string, p Pane) Pane {
	wp := p
	wp.Location = wrapCompositeLocation(owner, p.Location)
	wp.ID = wrapComposite(owner, p.ID)
	wp.Window = wrapComposite(owner, p.Window)
	if p.Locator != "" {
		wp.Locator = owner + ":" + p.Locator
	} else if rawTarget := p.Target(); rawTarget != "" {
		wp.Locator = owner + ":" + rawTarget
	}
	return wp
}

func unwrapCompositeLocation(loc Location) (owner string, raw Location, ok bool) {
	owner, inst, ok := strings.Cut(loc.Instance, compositeSep)
	if !ok || owner == "" {
		return "", loc, false
	}
	loc.Instance = inst
	return owner, loc, true
}

// UnwrapLocation extracts a composite owner prefix ("tmux::...") from loc.Instance.
func UnwrapLocation(loc Location) (owner string, raw Location, ok bool) {
	return unwrapCompositeLocation(loc)
}

// UnwrapValue extracts a composite owner prefix ("tmux::...") from an ID or locator.
func UnwrapValue(value string) (owner, raw string, ok bool) {
	return unwrapComposite(value)
}

func (c *compositeMux) memberByName(name string) (compositeMember, bool) {
	for _, m := range c.members {
		if m.name == name {
			return m, true
		}
	}
	return compositeMember{}, false
}

// LaunchBackendName reports which backend will execute a launch command.
// Pass the selected Location instance, or the target string used by Open.
func LaunchBackendName(m Multiplexer, cfg config.Config, destination string) string {
	c, ok := m.(*compositeMux)
	if !ok {
		return BackendName(m, cfg)
	}
	if owner, _, explicit := unwrapComposite(destination); explicit {
		return owner
	}
	primary, _ := c.primaryActive()
	return primary.name
}

func (c *compositeMux) primaryActive() (compositeMember, bool) {
	for _, m := range c.members {
		if m.backend.Active() && m.backend.HasWindows() {
			return m, true
		}
	}
	for _, m := range c.members {
		if m.backend.Active() {
			return m, true
		}
	}
	return compositeMember{}, false
}

func (c *compositeMux) Active() bool {
	for _, m := range c.members {
		if m.backend.Active() {
			return true
		}
	}
	return false
}

// ActiveMembers returns the names of currently active member multiplexers.
func (c *compositeMux) ActiveMembers() []string {
	active := make([]bool, len(c.members))
	var wg sync.WaitGroup
	for i, m := range c.members {
		wg.Add(1)
		go func(idx int, b Multiplexer) {
			defer wg.Done()
			active[idx] = b.Active()
		}(i, m.backend)
	}
	wg.Wait()
	var out []string
	for i, ok := range active {
		if ok {
			out = append(out, c.members[i].name)
		}
	}
	return out
}

func (c *compositeMux) HasWindows() bool {
	for _, m := range c.members {
		if m.backend.Active() && m.backend.HasWindows() {
			return true
		}
	}
	for _, m := range c.members {
		if m.backend.HasWindows() {
			return true
		}
	}
	return false
}

func (c *compositeMux) Open(dir, title, cmd, sessionID, target string, focus bool) error {
	return c.OpenWithEndpoint(dir, title, cmd, sessionID, target, "", focus)
}

func (c *compositeMux) OpenWithEndpoint(dir, title, cmd, sessionID, target, endpoint string, focus bool) error {
	openMember := func(m compositeMember, tgt string) error {
		if endpoint != "" {
			if eo, ok := m.backend.(EndpointOpener); ok {
				return eo.OpenWithEndpoint(dir, title, cmd, sessionID, tgt, endpoint, focus)
			}
		}
		return m.backend.Open(dir, title, cmd, sessionID, tgt, focus)
	}
	if owner, rawTarget, ok := unwrapComposite(target); ok {
		m, found := c.memberByName(owner)
		if !found {
			return fmt.Errorf("unknown multiplexer %q in target %q", owner, target)
		}
		if !m.backend.Active() {
			return fmt.Errorf("multiplexer %q is not active", owner)
		}
		return openMember(m, rawTarget)
	}
	m, ok := c.primaryActive()
	if !ok {
		return errNoMux
	}
	return openMember(m, target)
}

func (c *compositeMux) Inventory() (Inventory, error) {
	return c.inventory(nil)
}

func (c *compositeMux) inventory(query *ternJournalQuery) (Inventory, error) {
	type result struct {
		member compositeMember
		active bool
		inv    Inventory
		err    error
	}

	results := make([]result, len(c.members))
	var wg sync.WaitGroup
	for i, m := range c.members {
		wg.Add(1)
		go func(idx int, member compositeMember) {
			defer wg.Done()
			if (query != nil && query.file == "" && member.name != "tern") || !member.backend.Active() {
				results[idx] = result{member: member, active: false}
				return
			}
			var sub Inventory
			var err error
			if query != nil && member.name == "tern" {
				sub, err = query.inventory(member.backend)
			} else if insp, ok := member.backend.(Inspector); ok {
				sub, err = insp.Inventory()
			} else {
				panes := member.backend.Panes()
				sub = Inventory{
					Scope:    member.name + ":",
					Windows:  map[string]LocationRecord{},
					Complete: false,
				}
				sub.indexPanes(panes)
			}
			results[idx] = result{member: member, active: true, inv: sub, err: err}
		}(i, m)
	}
	wg.Wait()

	merged := Inventory{
		Windows: map[string]LocationRecord{},
	}
	var allNames []string
	var allPanes []Pane
	var allDeadPanes []Pane
	var firstErr error
	activeOK := 0
	allComplete := true
	owners := map[string]string{}
	memberScopes := map[string]string{}
	memberComplete := map[string]bool{}
	memberUnverifiedTags := map[string]map[string]bool{}
	memberUnverifiedPi := map[string]bool{}

	for _, res := range results {
		allNames = append(allNames, res.member.name)
		if !res.active {
			continue
		}
		if res.err != nil {
			axlog.Printf("composite mux %q inventory: %v", res.member.name, res.err)
			if firstErr == nil {
				firstErr = res.err
			}
			allComplete = false
			continue
		}
		activeOK++
		if res.inv.Scope != "" {
			memberScopes[res.member.name] = res.inv.Scope
		}
		memberComplete[res.member.name] = res.inv.Complete
		if !res.inv.Complete {
			allComplete = false
		}
		if merged.OriginPane == "" && !merged.Origin.IsTarget() && (res.inv.OriginPane != "" || res.inv.Origin.IsTarget()) {
			merged.Origin = wrapCompositeLocation(res.member.name, res.inv.Origin)
			merged.OriginPane = wrapComposite(res.member.name, res.inv.OriginPane)
		}
		for _, rec := range res.inv.Windows {
			wrappedLoc := wrapCompositeLocation(res.member.name, rec.Location)
			key := wrappedLoc.Key()
			rec.Location = wrappedLoc
			rec.Agents = slices.Clone(rec.Agents)
			rec.Latest = slices.Clone(rec.Latest)
			rec.Dirs = slices.Clone(rec.Dirs)
			rec.Panes = wrapCompositePaneRecords(res.member.name, rec.Panes)
			rec.RestoredPanes = slices.Clone(rec.RestoredPanes)
			rec.AgentEndpoints = cloneAgentEndpoints(rec.AgentEndpoints)
			rec.UnpinnedPanes = wrapCompositeUnpinnedPanes(res.member.name, rec.UnpinnedPanes)
			merged.Windows[key] = rec
		}
		for _, p := range res.inv.Panes {
			wp := p
			wp.Location = wrapCompositeLocation(res.member.name, p.Location)
			wp.ID = wrapComposite(res.member.name, p.ID)
			wp.Window = wrapComposite(res.member.name, p.Window)
			if p.Locator != "" {
				wp.Locator = res.member.name + ":" + p.Locator
			} else if rawTarget := p.Target(); rawTarget != "" {
				wp.Locator = res.member.name + ":" + rawTarget
			}
			if wp.SessionID != "" {
				owners[wp.SessionID] = res.member.name
			}
			allPanes = append(allPanes, wp)
		}
		for _, p := range res.inv.DeadPanes {
			wp := p
			wp.Location = wrapCompositeLocation(res.member.name, p.Location)
			wp.ID = wrapComposite(res.member.name, p.ID)
			wp.Window = wrapComposite(res.member.name, p.Window)
			if p.Locator != "" {
				wp.Locator = res.member.name + ":" + p.Locator
			} else if rawTarget := p.Target(); rawTarget != "" {
				wp.Locator = res.member.name + ":" + rawTarget
			}
			allDeadPanes = append(allDeadPanes, wp)
		}
		if len(res.inv.unverifiedTags) > 0 {
			if memberUnverifiedTags[res.member.name] == nil {
				memberUnverifiedTags[res.member.name] = map[string]bool{}
			}
			for tag := range res.inv.unverifiedTags {
				if merged.unverifiedTags == nil {
					merged.unverifiedTags = map[string]bool{}
				}
				merged.unverifiedTags[tag] = true
				memberUnverifiedTags[res.member.name][tag] = true
			}
		}
		if res.inv.unverifiedPi {
			merged.unverifiedPi = true
			memberUnverifiedPi[res.member.name] = true
		}
	}

	// Use the configured member list (not activeNames) so one backend going
	// offline never changes the composite Scope, native session IDs, or history
	// file path for sessions owned by other backends.
	merged.Scope = "composite:" + strings.Join(allNames, "+")
	merged.Panes = allPanes
	merged.DeadPanes = allDeadPanes
	merged.Complete = activeOK > 0 && allComplete
	merged.memberScopes = memberScopes
	merged.memberComplete = memberComplete
	merged.memberUnverifiedTags = memberUnverifiedTags
	merged.memberUnverifiedPi = memberUnverifiedPi
	if query == nil {
		registerCompositeScopes(merged.Scope, memberScopes)
		deduplicateTernTmuxViewers(&merged)

		c.mu.Lock()
		c.sessionOwner = owners
		c.mu.Unlock()
	} else {
		// A partial read must never replace the composite's routing table.
		merged.Complete = false
	}

	if activeOK == 0 && firstErr != nil {
		return merged, firstErr
	}
	return merged, nil
}

func (c *compositeMux) Panes() []Pane {
	inv, _ := c.Inventory()
	return inv.Panes
}

func (c *compositeMux) Focus(window string) error {
	if owner, raw, ok := unwrapComposite(window); ok {
		m, found := c.memberByName(owner)
		if !found {
			return fmt.Errorf("unknown multiplexer %q for target %q", owner, window)
		}
		return m.backend.Focus(raw)
	}
	if owner, raw, ok := strings.Cut(window, ":"); ok && owner != "" && raw != "" {
		if m, found := c.memberByName(owner); found {
			return m.backend.Focus(raw)
		}
	}
	var lastErr error
	for _, m := range c.members {
		if !m.backend.Active() {
			continue
		}
		if err := m.backend.Focus(window); err == nil {
			return nil
		} else {
			lastErr = err
		}
	}
	if lastErr != nil {
		return lastErr
	}
	return errNoMux
}

func (c *compositeMux) locationOwner(loc Location) (compositeMember, Location, error) {
	owner, raw, explicit := unwrapCompositeLocation(loc)
	if !explicit {
		m, ok := c.primaryActive()
		if !ok {
			return compositeMember{}, Location{}, errNoMux
		}
		return m, raw, nil
	}
	m, ok := c.memberByName(owner)
	if !ok {
		return compositeMember{}, Location{}, fmt.Errorf("unknown multiplexer %q for location %q", owner, loc.DisplayPath())
	}
	if !m.backend.Active() {
		return compositeMember{}, Location{}, fmt.Errorf("multiplexer %q is not active", owner)
	}
	return m, raw, nil
}

func (c *compositeMux) FocusLocation(loc Location) (string, error) {
	m, rawLoc, err := c.locationOwner(loc)
	if err != nil {
		return "", err
	}
	wa, ok := m.backend.(WindowActions)
	if !ok {
		return "", fmt.Errorf("multiplexer %q does not support focusing locations", m.name)
	}
	paneID, err := wa.FocusLocation(rawLoc)
	if err != nil {
		return "", err
	}
	return wrapComposite(m.name, paneID), nil
}

func (c *compositeMux) NewPane(loc Location, cmd string) error {
	m, rawLoc, err := c.locationOwner(loc)
	if err != nil {
		return err
	}
	wa, ok := m.backend.(WindowActions)
	if !ok {
		return fmt.Errorf("multiplexer %q does not support opening panes in locations", m.name)
	}
	return wa.NewPane(rawLoc, cmd)
}

func (c *compositeMux) StagePane(loc Location, cmd string) error {
	m, rawLoc, err := c.locationOwner(loc)
	if err != nil {
		return err
	}
	if stager, ok := m.backend.(interface{ StagePane(Location, string) error }); ok {
		return stager.StagePane(rawLoc, cmd)
	}
	wa, ok := m.backend.(WindowActions)
	if !ok {
		return fmt.Errorf("multiplexer %q does not support staging panes in locations", m.name)
	}
	return wa.NewPane(rawLoc, cmd)
}

func (c *compositeMux) PlaceAgent(dst Location, req AgentPlacement) (Location, error) {
	m, rawDst, err := c.locationOwner(dst)
	if err != nil {
		return Location{}, err
	}
	placer, ok := m.backend.(AgentPlacer)
	if !ok {
		wa, canSplit := m.backend.(WindowActions)
		if !canSplit || !rawDst.IsTarget() || req.Pane != "" || req.NativePID != 0 || req.Command == "" {
			return Location{}, fmt.Errorf("multiplexer %q does not support placing Sessions here", m.name)
		}
		cmd := req.Command
		if req.Dir != "" {
			cmd = "cd " + shell.QuotePosix(req.Dir) + " || exit 1; " + cmd
		}
		if err := wa.NewPane(rawDst, cmd); err != nil {
			return Location{}, err
		}
		return wrapCompositeLocation(m.name, rawDst), nil
	}
	if pOwner, rawPane, hasPrefix := unwrapComposite(req.Pane); hasPrefix {
		if pOwner == m.name {
			req.Pane = rawPane
		} else {
			return Location{}, fmt.Errorf("cannot move live pane across multiplexers (%s -> %s)", pOwner, m.name)
		}
	}
	placed, err := placer.PlaceAgent(rawDst, req)
	if err != nil {
		return Location{}, err
	}
	return wrapCompositeLocation(m.name, placed), nil
}

func (c *compositeMux) PlaceAgentPane(dst Location, req AgentPlacement) (Location, string, error) {
	m, rawDst, err := c.locationOwner(dst)
	if err != nil {
		return Location{}, "", err
	}
	if pOwner, rawPane, hasPrefix := unwrapComposite(req.Pane); hasPrefix {
		if pOwner == m.name {
			req.Pane = rawPane
		} else {
			return Location{}, "", fmt.Errorf("cannot move live pane across multiplexers (%s -> %s)", pOwner, m.name)
		}
	}
	if pp, ok := m.backend.(PanePlacer); ok {
		placed, paneID, err := pp.PlaceAgentPane(rawDst, req)
		if err != nil {
			return Location{}, "", err
		}
		if paneID != "" {
			paneID = wrapComposite(m.name, paneID)
		}
		return wrapCompositeLocation(m.name, placed), paneID, nil
	}
	placed, err := c.PlaceAgent(dst, req)
	return placed, "", err
}

func (c *compositeMux) RestoreWindow(saved Location, req AgentPlacement, focus bool) error {
	m, rawSaved, err := c.locationOwner(saved)
	if err != nil {
		return err
	}
	restorer, ok := m.backend.(WindowRestorer)
	if !ok {
		return fmt.Errorf("multiplexer %q cannot restore a location", m.name)
	}
	if pOwner, rawPane, hasPrefix := unwrapComposite(req.Pane); hasPrefix {
		if pOwner != m.name {
			return fmt.Errorf("cannot restore live pane across multiplexers (%s -> %s)", pOwner, m.name)
		}
		req.Pane = rawPane
	}
	return restorer.RestoreWindow(rawSaved, req, focus)
}

func (c *compositeMux) RestorePane(dst Location, paneID string, expectedPID int, req AgentPlacement) error {
	m, rawDst, err := c.locationOwner(dst)
	if err != nil {
		return err
	}
	restorer, ok := m.backend.(PaneRestorer)
	if !ok {
		return fmt.Errorf("multiplexer %q cannot restore a pane in place", m.name)
	}
	if pOwner, rawPane, hasPrefix := unwrapComposite(paneID); hasPrefix {
		if pOwner != m.name {
			return fmt.Errorf("cannot restore pane across multiplexers (%s -> %s)", pOwner, m.name)
		}
		paneID = rawPane
	}
	return restorer.RestorePane(rawDst, paneID, expectedPID, req)
}

func (c *compositeMux) RestoreSplit(dst Location, req AgentPlacement) error {
	m, rawDst, err := c.locationOwner(dst)
	if err != nil {
		return err
	}
	if restorer, ok := m.backend.(SplitRestorer); ok {
		return restorer.RestoreSplit(rawDst, req)
	}
	return RestoreSplitWithAgentPlacer(m.backend, rawDst, req)
}

func (c *compositeMux) ReadScrollback(target string, lines int) (string, error) {
	if owner, raw, ok := unwrapComposite(target); ok {
		m, found := c.memberByName(owner)
		if !found {
			return "", fmt.Errorf("unknown multiplexer %q for target %q", owner, target)
		}
		if sr, ok := m.backend.(ScrollbackReader); ok {
			return sr.ReadScrollback(raw, lines)
		}
		if sr, ok := m.backend.(ScreenReader); ok {
			return sr.ReadScreen(raw)
		}
		return "", fmt.Errorf("multiplexer %q does not support reading scrollback", owner)
	}
	if owner, raw, ok := strings.Cut(target, ":"); ok && owner != "" && raw != "" {
		if m, found := c.memberByName(owner); found {
			if sr, ok := m.backend.(ScrollbackReader); ok {
				return sr.ReadScrollback(raw, lines)
			}
			if sr, ok := m.backend.(ScreenReader); ok {
				return sr.ReadScreen(raw)
			}
		}
	}
	for _, m := range c.members {
		if !m.backend.Active() {
			continue
		}
		if sr, ok := m.backend.(ScrollbackReader); ok {
			if out, err := sr.ReadScrollback(target, lines); err == nil {
				return out, nil
			}
		}
	}
	return c.ReadScreen(target)
}

func (c *compositeMux) ReadScreen(target string) (string, error) {
	if owner, raw, ok := unwrapComposite(target); ok {
		m, found := c.memberByName(owner)
		if !found {
			return "", fmt.Errorf("unknown multiplexer %q for target %q", owner, target)
		}
		sr, ok := m.backend.(ScreenReader)
		if !ok {
			return "", fmt.Errorf("multiplexer %q does not support reading screen contents", owner)
		}
		return sr.ReadScreen(raw)
	}
	if owner, raw, ok := strings.Cut(target, ":"); ok && owner != "" && raw != "" {
		if m, found := c.memberByName(owner); found {
			sr, ok := m.backend.(ScreenReader)
			if !ok {
				return "", fmt.Errorf("multiplexer %q does not support reading screen contents", owner)
			}
			return sr.ReadScreen(raw)
		}
	}
	for _, m := range c.members {
		if !m.backend.Active() {
			continue
		}
		if sr, ok := m.backend.(ScreenReader); ok {
			if out, err := sr.ReadScreen(target); err == nil {
				return out, nil
			}
		}
	}
	return "", fmt.Errorf("no active multiplexer could read screen for target %q", target)
}

func (c *compositeMux) ownerForSession(sessionID string) (compositeMember, bool) {
	c.mu.RLock()
	cached := c.sessionOwner[sessionID]
	c.mu.RUnlock()
	if cached != "" {
		if m, ok := c.memberByName(cached); ok && m.backend.Active() {
			if _, live := SessionPane(m.backend.Panes(), sessionID); live {
				return m, true
			}
		}
	}
	for _, m := range c.members {
		if !m.backend.Active() {
			continue
		}
		if _, live := SessionPane(m.backend.Panes(), sessionID); live {
			c.mu.Lock()
			c.sessionOwner[sessionID] = m.name
			c.mu.Unlock()
			return m, true
		}
	}
	return compositeMember{}, false
}

func (c *compositeMux) Send(sessionID, text string, enter bool) error {
	if owner, raw, ok := unwrapComposite(sessionID); ok {
		m, found := c.memberByName(owner)
		if !found {
			return fmt.Errorf("unknown multiplexer %q for session %q", owner, sessionID)
		}
		return m.backend.Send(raw, text, enter)
	}
	m, ok := c.ownerForSession(sessionID)
	if !ok {
		return fmt.Errorf("session %q not open in any active multiplexer", sessionID)
	}
	return m.backend.Send(sessionID, text, enter)
}

func verifyCompositeMemberPane(m compositeMember, raw, expectedSessionID string, verify PaneVerifier) error {
	if expectedSessionID == "" && verify == nil {
		return nil
	}
	insp, ok := m.backend.(Inspector)
	if !ok {
		return fmt.Errorf("session %q: multiplexer %q cannot verify pane ownership", cmp.Or(expectedSessionID, raw), m.name)
	}
	inv, err := insp.Inventory()
	if err != nil {
		return err
	}
	p, found := SessionPane(inv.Panes, raw)
	if !found {
		return fmt.Errorf("session %q is no longer open in %s", cmp.Or(expectedSessionID, raw), m.name)
	}
	effectiveExpected := effectiveExpectedSessionID(p, raw, expectedSessionID)
	return verifyPaneOwner(wrapCompositePane(m.name, p), effectiveExpected, loadHarnessNamesForSend(), verify)
}

func (c *compositeMux) SendVerified(target, expectedSessionID, text string, enter bool) error {
	return c.SendChecked(target, expectedSessionID, text, enter, nil)
}

func (c *compositeMux) SendChecked(target, expectedSessionID, text string, enter bool, verify PaneVerifier) error {
	var (
		m   compositeMember
		raw string
	)
	if owner, unwrapped, ok := unwrapComposite(target); ok {
		foundM, found := c.memberByName(owner)
		if !found {
			return fmt.Errorf("unknown multiplexer %q for session %q", owner, target)
		}
		m, raw = foundM, unwrapped
	} else {
		foundM, ok := c.ownerForSession(target)
		if !ok {
			return fmt.Errorf("session %q not open in any active multiplexer", target)
		}
		m, raw = foundM, target
	}
	var memberVerify PaneVerifier
	if verify != nil {
		owner := m.name
		memberVerify = func(p Pane) error {
			return verify(wrapCompositePane(owner, p))
		}
	}
	if cs, ok := m.backend.(CheckedSender); ok {
		return cs.SendChecked(raw, expectedSessionID, text, enter, memberVerify)
	}
	if vs, ok := m.backend.(VerifiedSender); ok && verify == nil {
		return vs.SendVerified(raw, expectedSessionID, text, enter)
	}
	if err := verifyCompositeMemberPane(m, raw, expectedSessionID, verify); err != nil {
		return err
	}
	return m.backend.Send(raw, text, enter)
}

func (c *compositeMux) Interrupt(sessionID string) error {
	if owner, raw, ok := unwrapComposite(sessionID); ok {
		m, found := c.memberByName(owner)
		if !found {
			return fmt.Errorf("unknown multiplexer %q for session %q", owner, sessionID)
		}
		return m.backend.Interrupt(raw)
	}
	m, ok := c.ownerForSession(sessionID)
	if !ok {
		return fmt.Errorf("session %q not open in any active multiplexer", sessionID)
	}
	return m.backend.Interrupt(sessionID)
}

func (c *compositeMux) InterruptVerified(target, expectedSessionID string) error {
	return c.InterruptChecked(target, expectedSessionID, nil)
}

func (c *compositeMux) InterruptChecked(target, expectedSessionID string, verify PaneVerifier) error {
	var (
		m   compositeMember
		raw string
	)
	if owner, unwrapped, ok := unwrapComposite(target); ok {
		foundM, found := c.memberByName(owner)
		if !found {
			return fmt.Errorf("unknown multiplexer %q for session %q", owner, target)
		}
		m, raw = foundM, unwrapped
	} else {
		foundM, ok := c.ownerForSession(target)
		if !ok {
			return fmt.Errorf("session %q not open in any active multiplexer", target)
		}
		m, raw = foundM, target
	}
	var memberVerify PaneVerifier
	if verify != nil {
		owner := m.name
		memberVerify = func(p Pane) error {
			return verify(wrapCompositePane(owner, p))
		}
	}
	if cs, ok := m.backend.(CheckedSender); ok {
		return cs.InterruptChecked(raw, expectedSessionID, memberVerify)
	}
	if vs, ok := m.backend.(VerifiedSender); ok && verify == nil {
		return vs.InterruptVerified(raw, expectedSessionID)
	}
	if err := verifyCompositeMemberPane(m, raw, expectedSessionID, verify); err != nil {
		return err
	}
	return m.backend.Interrupt(raw)
}

func (c *compositeMux) PaneTail(sessionID string, lines int) string {
	m, ok := c.ownerForSession(sessionID)
	if !ok {
		return ""
	}
	return m.backend.PaneTail(sessionID, lines)
}

func (c *compositeMux) MoveWindow(sessionID, target string) error {
	m, ok := c.ownerForSession(sessionID)
	if !ok {
		return fmt.Errorf("no window running %s", sessionID)
	}
	if owner, rawTarget, hasPrefix := unwrapComposite(target); hasPrefix {
		if owner != m.name {
			return fmt.Errorf("cannot move session %s across multiplexers (%s -> %s)", sessionID, m.name, owner)
		}
		target = rawTarget
	}
	return m.backend.MoveWindow(sessionID, target)
}

func (c *compositeMux) CloseWindow(sessionID string) error {
	return c.closeChecked(sessionID, "", nil)
}

func (c *compositeMux) closeChecked(sessionID, expected string, verify PaneVerifier) error {
	if owner, raw, ok := unwrapComposite(sessionID); ok {
		m, found := c.memberByName(owner)
		if !found || !m.backend.Active() || raw == "" {
			return fmt.Errorf("no live pane %q", sessionID)
		}
		var memberVerify PaneVerifier
		if verify != nil {
			memberVerify = func(p Pane) error { return verify(wrapCompositePane(owner, p)) }
		}
		return CloseChecked(m.backend, raw, expected, memberVerify)
	}
	m, ok := c.ownerForSession(sessionID)
	if !ok {
		return fmt.Errorf("no window running %s", sessionID)
	}
	return m.backend.CloseWindow(sessionID)
}

func (c *compositeMux) createLocation(parent Location, name string) (Location, error) {
	m, rawParent, err := c.locationOwner(parent)
	if err != nil {
		return Location{}, err
	}
	mgr, ok := m.backend.(locationManager)
	if !ok {
		return Location{}, fmt.Errorf("multiplexer %q does not support creating locations", m.name)
	}
	created, err := mgr.createLocation(rawParent, name)
	if err != nil {
		return Location{}, err
	}
	return wrapCompositeLocation(m.name, created), nil
}

func (c *compositeMux) changeLocation(loc Location, verb, value string, dest Location) error {
	m, rawLoc, err := c.locationOwner(loc)
	if err != nil {
		return err
	}
	rawDest := dest
	if dest.Instance != "" {
		destOwner, unwrappedDest, hasOwner := unwrapCompositeLocation(dest)
		if hasOwner && destOwner != m.name {
			return fmt.Errorf("cannot %s location across different multiplexers (%s -> %s)", cmp.Or(verb, "edit"), m.name, destOwner)
		}
		rawDest = unwrappedDest
	}
	mgr, ok := m.backend.(locationManager)
	if !ok {
		return fmt.Errorf("multiplexer %q does not support editing locations", m.name)
	}
	return mgr.changeLocation(rawLoc, verb, value, rawDest)
}
