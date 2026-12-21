package mux

import (
	"cmp"
	"crypto/sha256"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/agentswitch-org/ax/internal/axdir"
	"github.com/agentswitch-org/ax/internal/axlog"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/live"
)

type Location struct {
	Instance  string
	SessionID string
	Session   string
	WindowID  string
	Window    string
}

// IsTarget distinguishes a concrete parent/child address from a parent or filter.
func (l Location) IsTarget() bool { return l.SessionID != "" && l.WindowID != "" }

// DisplayName uses the native label, falling back to the ID for unnamed
// locations. Neither a mux name nor an ID should inject terminal controls.
func (l Location) DisplayName() string {
	name := cmp.Or(l.Session, l.SessionID)
	if l.IsTarget() {
		name = cmp.Or(l.Window, l.WindowID)
	}
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, name)
}

func (l Location) DisplayPath() string {
	child := l.DisplayName()
	if !l.IsTarget() {
		return child
	}
	l.WindowID = ""
	return l.DisplayName() + " / " + child
}

func (l Location) ParentKey() string { return l.Instance + "\x00" + l.SessionID }
func (l Location) Key() string       { return l.ParentKey() + "\x00" + l.WindowID }

// PaneRecord captures the last observed live Session bound to a specific pane
// slot inside a Target so AX can restore dead harness Sessions into their exact
// resurrected panes after a mux server restart.
type PaneRecord struct {
	PaneIndex int       `json:"pane_index"`
	PaneID    string    `json:"pane_id,omitempty"`
	SessionID string    `json:"session_id"`
	Harness   string    `json:"harness,omitempty"`
	Cwd       string    `json:"cwd,omitempty"`
	Title     string    `json:"title,omitempty"`
	Endpoint  string    `json:"endpoint,omitempty"`
	Yolo      bool      `json:"yolo,omitempty"`
	UpdatedAt time.Time `json:"updated_at,omitzero"`
}

type LocationRecord struct {
	Location
	WindowIndex    int                 `json:"window_index,omitempty"`
	WindowLayout   string              `json:"window_layout,omitempty"`
	LastSeen       time.Time           `json:"last_seen,omitzero"`
	Agents         []string            `json:",omitempty"`
	Latest         []string            `json:",omitempty"`
	Dirs           []string            `json:",omitempty"`
	Panes          []PaneRecord        `json:"panes,omitempty"`
	RestoredPanes  []string            `json:"restored_panes,omitempty"`
	AgentEndpoints map[string][]string `json:"agent_endpoints,omitempty"`
	UnpinnedPanes  map[string][]string `json:"unpinned_panes,omitempty"`
}

type Inventory struct {
	completeTmux         bool              // authoritative list-panes -a; partial placement updates cannot prove a link disappeared
	Complete             bool              // authoritative full mux snapshot; allows auto-pruning empty closed Locations
	memberScopes         map[string]string // composite mode: member name -> native member Scope
	memberComplete       map[string]bool   // composite mode: member name -> native member Complete
	memberUnverifiedTags map[string]map[string]bool
	memberUnverifiedPi   map[string]bool
	unverifiedTags       map[string]bool
	unverifiedPi         bool
	Origin               Location
	OriginPane           string // exact source terminal, not the temporary picker pane
	Scope                string
	Windows              map[string]LocationRecord
	Panes                []Pane
	viewerPanes          []Pane // hidden cross-mux viewport blocks kept for viewer reuse
	DeadPanes            []Pane
	LiveSessions         map[string]Pane
}

func (i Inventory) ternViewerSearchPanes() []Pane {
	if len(i.viewerPanes) == 0 {
		return i.Panes
	}
	out := make([]Pane, 0, len(i.Panes)+len(i.viewerPanes))
	out = append(out, i.Panes...)
	out = append(out, i.viewerPanes...)
	return out
}

func (i Inventory) HasUnverifiedTag(agent string) bool {
	return agent != "" && i.unverifiedTags[agent]
}

func (i Inventory) HasUnverifiedPi() bool {
	return i.unverifiedPi
}

func (i Inventory) UnverifiedSessionError(agent, harness string, harnesses []config.Harness) error {
	if i.HasUnverifiedTag(agent) {
		return fmt.Errorf("could not verify live foreground transport for %q", agent)
	}
	if agent != "" && harness == "omp" {
		for _, p := range i.Panes {
			if p.Tag == agent && !p.Dead && !p.Shell() && IsOMPPane(p) && !VerifiedOMP(p, p.SessionID) {
				return fmt.Errorf("omp in pane %s has not reported its active Session", p.Target())
			}
		}
	}
	if agent != "" && isPiHarnessName(harness, harnesses) {
		for _, p := range i.Panes {
			if p.Tag == agent && p.SessionID == "" && !p.Dead && !p.Shell() && IsPiPaneForConfig(p, nil, harnesses) {
				return fmt.Errorf("Pi is already open in pane %s, but has not reported its active session", p.Target())
			}
		}
	}
	if i.unverifiedPi && agent != "" && !strings.Contains(agent, "/") && (harness == "" || isPiHarnessName(harness, harnesses)) {
		return fmt.Errorf("could not verify live Pi session for %q", agent)
	}
	return nil
}

func (i Inventory) MemberScopes() map[string]string {
	if !strings.HasPrefix(i.Scope, "composite:") {
		if len(i.memberScopes) == 0 {
			return nil
		}
		return maps.Clone(i.memberScopes)
	}
	if len(i.memberScopes) == 0 {
		return map[string]string{}
	}
	return maps.Clone(i.memberScopes)
}

func (i Inventory) ScopeSignature() string {
	if len(i.memberScopes) == 0 {
		return i.Scope
	}
	names := make([]string, 0, len(i.memberScopes))
	for name := range i.memberScopes {
		names = append(names, name)
	}
	slices.Sort(names)
	var b strings.Builder
	b.WriteString(i.Scope)
	for _, name := range names {
		b.WriteByte('\x00')
		b.WriteString(name)
		b.WriteByte('=')
		b.WriteString(i.memberScopes[name])
	}
	return b.String()
}

func (i Inventory) TmuxSocket(loc Location) (string, bool) {
	rec, ok := i.Windows[loc.Key()]
	if !ok || !loc.IsTarget() || rec.Instance != loc.Instance || rec.SessionID != loc.SessionID || rec.WindowID != loc.WindowID {
		return "", false
	}
	scope := i.Scope
	owner, raw, wrapped := unwrapCompositeLocation(loc)
	if strings.HasPrefix(scope, "composite:") {
		if !wrapped || owner != "tmux" {
			return "", false
		}
		scope = i.memberScopes[owner]
	} else if wrapped {
		return "", false
	}
	if raw.Instance == "" || !strings.HasPrefix(scope, "tmux:") {
		return "", false
	}
	socket := strings.TrimPrefix(scope, "tmux:")
	if filepath.IsAbs(raw.Instance) && raw.Instance != socket {
		return "", false
	}
	return socket, filepath.IsAbs(socket)
}

type Inspector interface {
	Inventory() (Inventory, error)
}

type WindowActions interface {
	// FocusLocation returns the ID of the pane entered, if known.
	FocusLocation(Location) (string, error)
	NewPane(Location, string) error
}

func (i *Inventory) add(l Location, agent string) {
	if agent != "" && !l.IsTarget() {
		return
	}
	key := l.Key()
	r := i.Windows[key]
	r.Location = l
	if agent != "" && !slices.Contains(r.Agents, agent) {
		r.Agents = append(r.Agents, agent)
	}
	if agent != "" && !slices.Contains(r.Latest, agent) {
		r.Latest = append(r.Latest, agent)
	}
	i.Windows[key] = r
}

func (i *Inventory) Associate(p Pane, agent string) {
	if p.Location.IsTarget() {
		i.add(p.Location, agent)
	}
}

func (i *Inventory) Disassociate(p Pane, agent string) {
	if !p.Location.IsTarget() || agent == "" || i.Windows == nil {
		return
	}
	key := p.Location.Key()
	r, ok := i.Windows[key]
	if !ok {
		return
	}
	r.Agents = slices.DeleteFunc(r.Agents, func(a string) bool { return a == agent })
	r.Latest = slices.DeleteFunc(r.Latest, func(a string) bool { return a == agent })
	r.Panes = slices.DeleteFunc(r.Panes, func(pr PaneRecord) bool {
		return pr.SessionID == agent && (p.ID == "" || pr.PaneID == "" || pr.PaneID == p.ID)
	})
	if r.AgentEndpoints != nil {
		delete(r.AgentEndpoints, agent)
		for _, pr := range r.Panes {
			if pr.SessionID == agent {
				recordAgentEndpoint(&r.AgentEndpoints, pr.SessionID, pr.Endpoint)
			}
		}
		if len(r.AgentEndpoints) == 0 {
			r.AgentEndpoints = nil
		}
	}
	if r.UnpinnedPanes != nil {
		delete(r.UnpinnedPanes, agent)
		for _, pr := range r.Panes {
			if pr.SessionID == agent && pr.Endpoint == "" {
				recordAgentEndpoint(&r.UnpinnedPanes, pr.SessionID, pr.PaneID)
			}
		}
		if len(r.UnpinnedPanes) == 0 {
			r.UnpinnedPanes = nil
		}
	}
	i.Windows[key] = r
}

// RecordPaneBinding associates a live pane with a resumable Session ID,
// harness name, and YOLO permission mode on its Target's LocationRecord.
// Native-only unlinked `pane-...` IDs are ignored because they cannot be resumed.
func (i *Inventory) RecordPaneBinding(p Pane, sessionID, harness string, yolo bool, now time.Time) {
	if i == nil || !p.Location.IsTarget() || sessionID == "" || isNativePaneID(sessionID) {
		return
	}
	if i.Windows == nil {
		i.Windows = map[string]LocationRecord{}
	}
	i.add(p.Location, sessionID)
	key := p.Location.Key()
	r := i.Windows[key]
	if p.WindowIndex > 0 || r.WindowIndex == 0 {
		r.WindowIndex = p.WindowIndex
	}
	if p.Cwd != "" {
		dir := filepath.Clean(p.Cwd)
		if !slices.Contains(r.Dirs, dir) {
			r.Dirs = append(r.Dirs, dir)
			slices.Sort(r.Dirs)
		}
	}
	rec := PaneRecord{
		PaneIndex: p.PaneIndex,
		PaneID:    p.ID,
		SessionID: sessionID,
		Harness:   harness,
		Cwd:       cleanPathIfSet(p.Cwd),
		Title:     p.Title,
		Endpoint:  p.Endpoint,
		Yolo:      yolo,
		UpdatedAt: now,
	}
	r.Panes = upsertPaneRecord(r.Panes, rec)
	if rec.Endpoint != "" {
		recordAgentEndpoint(&r.AgentEndpoints, sessionID, rec.Endpoint)
	}
	if !now.IsZero() {
		r.LastSeen = now
	}
	if rec.Endpoint == "" {
		recordAgentEndpoint(&r.UnpinnedPanes, sessionID, rec.PaneID)
	} else if r.UnpinnedPanes != nil && rec.PaneID != "" {
		pids := slices.DeleteFunc(r.UnpinnedPanes[sessionID], func(pid string) bool { return pid == rec.PaneID })
		if len(pids) == 0 {
			delete(r.UnpinnedPanes, sessionID)
		} else {
			r.UnpinnedPanes[sessionID] = pids
		}
		if len(r.UnpinnedPanes) == 0 {
			r.UnpinnedPanes = nil
		}
	}
	i.Windows[key] = r
}

func recordAgentEndpoint(dst *map[string][]string, sessionID, endpoint string) bool {
	if !strings.Contains(sessionID, "/") {
		return false
	}
	if *dst == nil {
		*dst = map[string][]string{}
	}
	if slices.Contains((*dst)[sessionID], endpoint) {
		return false
	}
	(*dst)[sessionID] = append((*dst)[sessionID], endpoint)
	return true
}

func recordPaneEndpoints(dst *map[string][]string, panes []PaneRecord) bool {
	changed := false
	for _, pr := range panes {
		if recordAgentEndpoint(dst, pr.SessionID, pr.Endpoint) {
			changed = true
		}
	}
	return changed
}

func mergeAgentEndpoints(dst *map[string][]string, src map[string][]string) bool {
	if len(src) == 0 {
		return false
	}
	changed := false
	for id, eps := range src {
		for _, ep := range eps {
			if recordAgentEndpoint(dst, id, ep) {
				changed = true
			}
		}
	}
	return changed
}

func samePhysicalPaneRecord(a, b PaneRecord) bool {
	if a.PaneID != "" && b.PaneID != "" {
		return a.PaneID == b.PaneID
	}
	return a.PaneIndex == b.PaneIndex
}

func resolveUpgradedUnpinned(dst *map[string][]string, unpinned *map[string][]string, stillUnpinnedIDs map[string]bool, upgradedElsewhere func(string, string) string, stillLiveUnpinned func(string, string) bool) bool {
	if *unpinned == nil || (upgradedElsewhere == nil && stillLiveUnpinned == nil) {
		return false
	}
	changed := false
	for id, pids := range *unpinned {
		upgradedAny := false
		kept := make([]string, 0, len(pids))
		for _, pid := range pids {
			if pid != "" {
				if upgradedElsewhere != nil {
					if ep := upgradedElsewhere(pid, id); ep != "" {
						recordAgentEndpoint(dst, id, ep)
						upgradedAny = true
						changed = true
						continue
					}
				}
				if stillLiveUnpinned != nil && !stillLiveUnpinned(pid, id) {
					if !slices.Contains(kept, "") {
						kept = append(kept, "")
					}
					changed = true
					continue
				}
			}
			if !slices.Contains(kept, pid) {
				kept = append(kept, pid)
			}
		}
		if len(kept) == 0 {
			delete(*unpinned, id)
		} else if !slices.Equal(kept, pids) {
			(*unpinned)[id] = kept
			changed = true
		}
		if upgradedAny && len(kept) == 0 && !stillUnpinnedIDs[id] && *dst != nil {
			eps := (*dst)[id]
			before := len(eps)
			eps = slices.DeleteFunc(eps, func(ep string) bool { return ep == "" })
			if len(eps) != before {
				if len(eps) == 0 {
					delete(*dst, id)
				} else {
					(*dst)[id] = eps
				}
				changed = true
			}
		}
	}
	if len(*unpinned) == 0 {
		*unpinned = nil
	}
	return changed
}

func reconcileAgentEndpoints(dst *map[string][]string, unpinned *map[string][]string, oldPanes, nextPanes []PaneRecord, nextEndpoints map[string][]string, upgradedElsewhere func(string, string) string, stillLiveUnpinned func(string, string) bool) bool {
	changed := false
	upgradedIDs := map[string]bool{}
	stillUnpinnedIDs := map[string]bool{}
	isLiveUnpinned := func(paneID, sessionID string) bool {
		for _, np := range nextPanes {
			if np.SessionID == sessionID && np.Endpoint == "" && np.PaneID == paneID {
				return true
			}
		}
		if stillLiveUnpinned == nil {
			return true
		}
		return stillLiveUnpinned(paneID, sessionID)
	}
	for _, np := range nextPanes {
		if strings.Contains(np.SessionID, "/") && np.Endpoint == "" {
			stillUnpinnedIDs[np.SessionID] = true
			if recordAgentEndpoint(unpinned, np.SessionID, np.PaneID) {
				changed = true
			}
		}
	}
	for _, old := range oldPanes {
		if !strings.Contains(old.SessionID, "/") {
			continue
		}
		if old.Endpoint == "" {
			upgradedEP := ""
			for _, np := range nextPanes {
				if np.SessionID == old.SessionID && np.Endpoint != "" && samePhysicalPaneRecord(old, np) {
					upgradedEP = np.Endpoint
					break
				}
			}
			if upgradedEP == "" && upgradedElsewhere != nil && old.PaneID != "" {
				upgradedEP = upgradedElsewhere(old.PaneID, old.SessionID)
			}
			if upgradedEP != "" {
				upgradedIDs[old.SessionID] = true
				if recordAgentEndpoint(dst, old.SessionID, upgradedEP) {
					changed = true
				}
				if *unpinned != nil {
					pids := (*unpinned)[old.SessionID]
					before := len(pids)
					pids = slices.DeleteFunc(pids, func(pid string) bool { return pid == old.PaneID })
					if len(pids) != before {
						if len(pids) == 0 {
							delete(*unpinned, old.SessionID)
						} else {
							(*unpinned)[old.SessionID] = pids
						}
						changed = true
					}
					if len(*unpinned) == 0 {
						*unpinned = nil
					}
				}
				continue
			}
			stillUnpinnedIDs[old.SessionID] = true
			paneTrack := old.PaneID
			if stillLiveUnpinned != nil && paneTrack != "" && !isLiveUnpinned(paneTrack, old.SessionID) {
				paneTrack = ""
			}
			if recordAgentEndpoint(unpinned, old.SessionID, paneTrack) {
				changed = true
			}
		}
		if recordAgentEndpoint(dst, old.SessionID, old.Endpoint) {
			changed = true
		}
	}
	var liveCheck func(string, string) bool
	if stillLiveUnpinned != nil {
		liveCheck = isLiveUnpinned
	}
	if resolveUpgradedUnpinned(dst, unpinned, stillUnpinnedIDs, upgradedElsewhere, liveCheck) {
		changed = true
	}
	if recordPaneEndpoints(dst, nextPanes) {
		changed = true
	}
	if mergeAgentEndpoints(dst, nextEndpoints) {
		changed = true
	}
	for id := range upgradedIDs {
		if stillUnpinnedIDs[id] || (*unpinned != nil && len((*unpinned)[id]) > 0) || *dst == nil {
			continue
		}
		eps := (*dst)[id]
		before := len(eps)
		eps = slices.DeleteFunc(eps, func(ep string) bool { return ep == "" })
		if len(eps) != before {
			if len(eps) == 0 {
				delete(*dst, id)
			} else {
				(*dst)[id] = eps
			}
			changed = true
		}
	}
	return changed
}

func cloneAgentEndpoints(src map[string][]string) map[string][]string {
	if len(src) == 0 {
		return nil
	}
	out := make(map[string][]string, len(src))
	for id, eps := range src {
		out[id] = slices.Clone(eps)
	}
	return out
}

func wrapCompositeUnpinnedPanes(owner string, src map[string][]string) map[string][]string {
	if len(src) == 0 {
		return nil
	}
	out := make(map[string][]string, len(src))
	for id, pids := range src {
		wrapped := make([]string, len(pids))
		for i, pid := range pids {
			if pid != "" {
				wrapped[i] = wrapComposite(owner, pid)
			}
		}
		out[id] = wrapped
	}
	return out
}

func unwrapCompositeUnpinnedPanes(src map[string][]string) map[string][]string {
	if len(src) == 0 {
		return nil
	}
	out := make(map[string][]string, len(src))
	for id, pids := range src {
		unwrapped := make([]string, len(pids))
		for i, pid := range pids {
			if _, raw, ok := unwrapComposite(pid); ok {
				unwrapped[i] = raw
			} else {
				unwrapped[i] = pid
			}
		}
		out[id] = unwrapped
	}
	return out
}

func isNativePaneID(id string) bool {
	if _, rest, ok := strings.Cut(id, "/"); ok {
		return strings.HasPrefix(rest, "pane-")
	}
	return strings.HasPrefix(id, "pane-")
}

func cleanPathIfSet(dir string) string {
	if strings.TrimSpace(dir) == "" {
		return ""
	}
	return filepath.Clean(dir)
}

func upsertPaneRecord(panes []PaneRecord, next PaneRecord) []PaneRecord {
	idx := -1
	for i, existing := range panes {
		bothHavePaneID := next.PaneID != "" && existing.PaneID != ""
		if (bothHavePaneID && existing.PaneID == next.PaneID) ||
			(!bothHavePaneID && existing.PaneIndex == next.PaneIndex && existing.SessionID == next.SessionID) ||
			(existing.PaneID == "" && next.PaneID == "" && existing.PaneIndex == next.PaneIndex) ||
			(!bothHavePaneID && existing.SessionID == next.SessionID) {
			idx = i
			break
		}
	}
	if idx >= 0 {
		prev := panes[idx]
		if next.Harness == "" {
			next.Harness = prev.Harness
		}
		if next.Cwd == "" {
			next.Cwd = prev.Cwd
		}
		if next.Title == "" {
			next.Title = prev.Title
		}
		if next.Endpoint == "" && prev.SessionID == next.SessionID && (prev.PaneID == "" || next.PaneID == "" || prev.PaneID == next.PaneID) {
			next.Endpoint = prev.Endpoint
		}
		if next.UpdatedAt.IsZero() {
			next.UpdatedAt = prev.UpdatedAt
		}
		panes[idx] = next
	} else {
		panes = append(panes, next)
	}
	sortPaneRecords(panes)
	return panes
}

func sortPaneRecords(panes []PaneRecord) {
	slices.SortFunc(panes, func(a, b PaneRecord) int {
		return cmp.Or(
			cmp.Compare(a.PaneIndex, b.PaneIndex),
			strings.Compare(a.PaneID, b.PaneID),
			strings.Compare(a.SessionID, b.SessionID),
		)
	})
}

func clonePaneRecords(panes []PaneRecord) []PaneRecord {
	if len(panes) == 0 {
		return nil
	}
	return slices.Clone(panes)
}

func wrapCompositePaneRecords(owner string, panes []PaneRecord) []PaneRecord {
	if len(panes) == 0 {
		return nil
	}
	out := make([]PaneRecord, len(panes))
	for i, pr := range panes {
		pr.PaneID = wrapComposite(owner, pr.PaneID)
		out[i] = pr
	}
	return out
}

func unwrapCompositePaneRecords(panes []PaneRecord) []PaneRecord {
	if len(panes) == 0 {
		return nil
	}
	out := make([]PaneRecord, len(panes))
	for i, pr := range panes {
		if _, raw, ok := unwrapComposite(pr.PaneID); ok {
			pr.PaneID = raw
		}
		out[i] = pr
	}
	return out
}

func paneRecordsSemanticallyEqual(a, b []PaneRecord) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].PaneIndex != b[i].PaneIndex ||
			a[i].PaneID != b[i].PaneID ||
			a[i].SessionID != b[i].SessionID ||
			a[i].Harness != b[i].Harness ||
			a[i].Cwd != b[i].Cwd ||
			a[i].Title != b[i].Title ||
			a[i].Endpoint != b[i].Endpoint ||
			a[i].Yolo != b[i].Yolo {
			return false
		}
	}
	return true
}

func paneRecordsExactEqual(a, b []PaneRecord) bool {
	if !paneRecordsSemanticallyEqual(a, b) {
		return false
	}
	for i := range a {
		if !a[i].UpdatedAt.Equal(b[i].UpdatedAt) {
			return false
		}
	}
	return true
}

func stripWindowLayoutSuffix(raw string) string {
	// Input format from tmux list-panes is "#{window_layout}:#{window_zoomed_flag}:#{window_active}".
	i := strings.LastIndexByte(raw, ':')
	if i <= 0 {
		return raw
	}
	j := strings.LastIndexByte(raw[:i], ':')
	if j <= 0 {
		return raw
	}
	return raw[:j]
}

var (
	compositeScopesMu sync.RWMutex
	compositeScopes   = map[string]map[string]string{}
)

func registerCompositeScopes(scope string, members map[string]string) {
	if !strings.HasPrefix(scope, "composite:") || len(members) == 0 {
		return
	}
	compositeScopesMu.Lock()
	defer compositeScopesMu.Unlock()
	cur := compositeScopes[scope]
	if cur == nil {
		cur = map[string]string{}
		compositeScopes[scope] = cur
	}
	for k, v := range members {
		if k != "" && v != "" {
			cur[k] = v
		}
	}
}

func compositeMemberScopes(scope string, explicit map[string]string) map[string]string {
	if !strings.HasPrefix(scope, "composite:") {
		return nil
	}
	out := map[string]string{}
	compositeScopesMu.RLock()
	for k, v := range compositeScopes[scope] {
		if k != "" && v != "" {
			out[k] = v
		}
	}
	compositeScopesMu.RUnlock()
	for k, v := range explicit {
		if k != "" && v != "" {
			out[k] = v
		}
	}
	for _, name := range strings.Split(strings.TrimPrefix(scope, "composite:"), "+") {
		name = strings.TrimSpace(name)
		if name == "" || out[name] != "" {
			continue
		}
		// Only synthesize fallback native scopes for known built-in muxes when
		// no live member scope was observed yet.
		switch name {
		case "tmux", "herdr", "herdr-app", "zellij", "tern":
			if sc := locationScope(name); sc != "" {
				out[name] = sc
			}
		}
	}
	return out
}

func locationHistoryPath(scope string) string {
	return filepath.Join(axdir.State("locations"), fmt.Sprintf("%x", sha256.Sum256([]byte(scope))))
}

func EditLocationHistory(scope string, edit func(map[string]LocationRecord) bool) (map[string]LocationRecord, error) {
	return EditLocationHistoryWithScopes(scope, nil, edit)
}

func EditLocationHistoryWithScopes(scope string, memberScopes map[string]string, edit func(map[string]LocationRecord) bool) (map[string]LocationRecord, error) {
	if strings.HasPrefix(scope, "composite:") {
		if memberScopes != nil {
			explicit := make(map[string]string, len(memberScopes))
			for k, v := range memberScopes {
				if k != "" && v != "" {
					explicit[k] = v
				}
			}
			if len(explicit) == 0 {
				return map[string]LocationRecord{}, nil
			}
			return editCompositeLocationHistory(explicit, edit)
		}
		if members := compositeMemberScopes(scope, nil); len(members) > 0 {
			return editCompositeLocationHistory(members, edit)
		}
	}
	return editSingleLocationHistory(scope, edit)
}

func readLocationHistory(scope string) (map[string]LocationRecord, error) {
	records := map[string]LocationRecord{}
	if err := axdir.ReadJSON(locationHistoryPath(scope)+".json", &records); err != nil && !os.IsNotExist(err) {
		return nil, err
	}
	if records == nil {
		return nil, fmt.Errorf("invalid location history")
	}
	return records, nil
}

func editSingleLocationHistory(scope string, edit func(map[string]LocationRecord) bool) (map[string]LocationRecord, error) {
	path := locationHistoryPath(scope)
	var records map[string]LocationRecord
	err := axdir.WithLock(path+".lock", func() error {
		var err error
		records, err = readLocationHistory(scope)
		if err == nil && edit != nil && edit(records) {
			return axdir.WriteJSON(path+".json", records)
		}
		return err
	})
	return records, err
}

func editCompositeLocationHistory(members map[string]string, edit func(map[string]LocationRecord) bool) (map[string]LocationRecord, error) {
	combined := map[string]LocationRecord{}
	scopes := slices.Compact(slices.Sorted(maps.Values(members)))
	before := make(map[string]map[string]LocationRecord, len(scopes))
	next := make(map[string]map[string]LocationRecord, len(scopes))
	var lock func(int) error
	lock = func(i int) error {
		if i < len(scopes) {
			return axdir.WithLock(locationHistoryPath(scopes[i])+".lock", func() error { return lock(i + 1) })
		}
		for _, scope := range scopes {
			records, err := readLocationHistory(scope)
			if err != nil {
				return err
			}
			before[scope] = records
			next[scope] = map[string]LocationRecord{}
		}
		for owner, scope := range members {
			for _, rec := range before[scope] {
				rec.Location = wrapCompositeLocation(owner, rec.Location)
				rec.Agents = slices.Clone(rec.Agents)
				rec.Latest = slices.Clone(rec.Latest)
				rec.Dirs = slices.Clone(rec.Dirs)
				rec.Panes = wrapCompositePaneRecords(owner, rec.Panes)
				combined[rec.Key()] = rec
			}
		}
		if edit == nil || !edit(combined) {
			return nil
		}
		for _, rec := range combined {
			owner, raw, ok := unwrapCompositeLocation(rec.Location)
			if scope, known := members[owner]; ok && known {
				rec.Location = raw
				rec.Panes = unwrapCompositePaneRecords(rec.Panes)
				next[scope][raw.Key()] = rec
			}
		}
		for _, scope := range scopes {
			if !locationRecordMapsEqual(before[scope], next[scope]) {
				if err := axdir.WriteJSON(locationHistoryPath(scope)+".json", next[scope]); err != nil {
					return err
				}
			}
		}
		return nil
	}
	if err := lock(0); err != nil {
		return nil, err
	}
	return combined, nil
}

func locationRecordMapsEqual(a, b map[string]LocationRecord) bool {
	if len(a) != len(b) {
		return false
	}
	for k, va := range a {
		vb, ok := b[k]
		if !ok || va.Location != vb.Location ||
			va.WindowIndex != vb.WindowIndex ||
			va.WindowLayout != vb.WindowLayout ||
			!va.LastSeen.Equal(vb.LastSeen) ||
			!slices.Equal(va.Agents, vb.Agents) ||
			!slices.Equal(va.Latest, vb.Latest) ||
			!slices.Equal(va.Dirs, vb.Dirs) ||
			!paneRecordsExactEqual(va.Panes, vb.Panes) {
			return false
		}
	}
	return true
}

func RememberLocations(inv Inventory) (map[string]LocationRecord, error) {
	if strings.HasPrefix(inv.Scope, "composite:") && len(inv.memberScopes) > 0 {
		return rememberCompositeLocations(inv)
	}
	return rememberSingleLocations(inv)
}

func rememberCompositeLocations(inv Inventory) (map[string]LocationRecord, error) {
	registerCompositeScopes(inv.Scope, inv.memberScopes)
	members := compositeMemberScopes(inv.Scope, inv.memberScopes)
	byOwner := make(map[string]map[string]LocationRecord, len(members))
	panesByOwner := make(map[string][]Pane, len(members))
	for _, rec := range inv.Windows {
		owner, rawLoc, ok := unwrapCompositeLocation(rec.Location)
		if !ok {
			continue
		}
		if byOwner[owner] == nil {
			byOwner[owner] = map[string]LocationRecord{}
		}
		rawRec := rec
		rawRec.Location = rawLoc
		rawRec.Panes = unwrapCompositePaneRecords(rec.Panes)
		rawRec.AgentEndpoints = cloneAgentEndpoints(rec.AgentEndpoints)
		rawRec.UnpinnedPanes = unwrapCompositeUnpinnedPanes(rec.UnpinnedPanes)
		byOwner[owner][rawRec.Key()] = rawRec
	}
	for _, p := range inv.Panes {
		owner, rawLoc, ok := unwrapCompositeLocation(p.Location)
		if !ok {
			continue
		}
		rawPane := p
		rawPane.Location = rawLoc
		if _, rawID, okID := unwrapComposite(p.ID); okID {
			rawPane.ID = rawID
		}
		if _, rawWin, okWin := unwrapComposite(p.Window); okWin {
			rawPane.Window = rawWin
		}
		panesByOwner[owner] = append(panesByOwner[owner], rawPane)
	}
	merged := make(map[string]LocationRecord, len(inv.Windows))
	var firstErr error
	for _, owner := range slices.Sorted(maps.Keys(members)) {
		subScope := members[owner]
		var (
			sub map[string]LocationRecord
			err error
		)
		if _, active := inv.memberScopes[owner]; active {
			subUnvTags := inv.memberUnverifiedTags[owner]
			if len(inv.memberUnverifiedTags) == 0 && len(inv.unverifiedTags) > 0 {
				subUnvTags = inv.unverifiedTags
			}
			subUnvPi := inv.memberUnverifiedPi[owner]
			if len(inv.memberUnverifiedPi) == 0 && inv.unverifiedPi {
				subUnvPi = inv.unverifiedPi
			}
			subInv := Inventory{
				Scope:          subScope,
				Windows:        byOwner[owner],
				Panes:          panesByOwner[owner],
				Complete:       inv.memberComplete[owner],
				completeTmux:   owner == "tmux" && inv.memberComplete[owner],
				unverifiedTags: subUnvTags,
				unverifiedPi:   subUnvPi,
			}
			if subInv.Windows == nil {
				subInv.Windows = map[string]LocationRecord{}
			}
			sub, err = rememberSingleLocations(subInv)
		} else {
			// Offline member: read its saved history without pruning live state.
			sub, err = editSingleLocationHistory(subScope, nil)
		}
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		for _, rec := range sub {
			wrapped := rec
			wrapped.Location = wrapCompositeLocation(owner, rec.Location)
			wrapped.Panes = wrapCompositePaneRecords(owner, rec.Panes)
			wrapped.AgentEndpoints = cloneAgentEndpoints(rec.AgentEndpoints)
			wrapped.UnpinnedPanes = wrapCompositeUnpinnedPanes(owner, rec.UnpinnedPanes)
			merged[wrapped.Key()] = wrapped
		}
	}
	// Ensure every live record in inv.Windows is present even if its member
	// history store was unwritable.
	for k, next := range inv.Windows {
		if _, ok := merged[k]; !ok {
			merged[k] = next
		}
	}
	if len(merged) == 0 && firstErr != nil {
		return nil, firstErr
	}
	return merged, firstErr
}

func paneMatchesUnverifiedSession(p Pane, sessionID string, unverifiedTags map[string]bool, hasExplicitUnv bool) bool {
	if !unverifiedTags[sessionID] {
		return false
	}
	if hasExplicitUnv && !p.paneUnverified {
		return false
	}
	if p.paneUnverifiedIDs != "" {
		return p.hasUnverifiedID(sessionID)
	}
	if p.Tag != "" {
		return p.Tag == sessionID
	}
	return p.Start != "" && strings.Contains(p.Start, restoreWrapperMarker(sessionID))
}

func rememberSingleLocations(inv Inventory) (map[string]LocationRecord, error) {
	now := time.Now().UTC()
	persisted, err := editSingleLocationHistory(inv.Scope, func(records map[string]LocationRecord) bool {
		type paneEndpointKey struct {
			instance  string
			paneID    string
			sessionID string
		}
		type knownEndpoint struct {
			endpoint string
			at       time.Time
			recKey   string
		}
		type paneIDKey struct {
			instance string
			paneID   string
		}
		type knownPane struct {
			record PaneRecord
			at     time.Time
			recKey string
		}
		knownEndpoints := map[paneEndpointKey]knownEndpoint{}
		knownPanes := map[paneIDKey]knownPane{}
		recKeys := make([]string, 0, len(records))
		for k := range records {
			recKeys = append(recKeys, k)
		}
		slices.Sort(recKeys)
		for _, k := range recKeys {
			rec := records[k]
			for _, pr := range rec.Panes {
				at := pr.UpdatedAt
				if at.IsZero() {
					at = rec.LastSeen
				}
				if rec.Instance != "" && pr.PaneID != "" && pr.SessionID != "" {
					pk := paneIDKey{rec.Instance, pr.PaneID}
					prevP, okP := knownPanes[pk]
					if !okP || at.After(prevP.at) || (at.Equal(prevP.at) && k > prevP.recKey) {
						knownPanes[pk] = knownPane{record: pr, at: at, recKey: k}
					}
				}
				if pr.Endpoint == "" || pr.PaneID == "" || !strings.Contains(pr.SessionID, "/") {
					continue
				}
				ek := paneEndpointKey{rec.Instance, pr.PaneID, pr.SessionID}
				prev, ok := knownEndpoints[ek]
				if !ok || at.After(prev.at) || (at.Equal(prev.at) && k > prev.recKey) {
					knownEndpoints[ek] = knownEndpoint{endpoint: pr.Endpoint, at: at, recKey: k}
				}
			}
		}
		changed := inv.completeTmux && followMovedWindows(records, inv.Windows)
		observed := map[string]bool{}
		liveInstances := map[string]bool{}
		liveUpgradedEndpoints := map[paneEndpointKey]string{}
		for _, row := range inv.Windows {
			if row.Instance != "" {
				liveInstances[row.Instance] = true
			}
			for _, agent := range row.Latest {
				observed[agent] = true
			}
			for _, pr := range row.Panes {
				if row.Instance != "" && pr.PaneID != "" && pr.Endpoint != "" && strings.Contains(pr.SessionID, "/") {
					liveUpgradedEndpoints[paneEndpointKey{row.Instance, pr.PaneID, pr.SessionID}] = pr.Endpoint
				}
			}
		}
		hasExplicitUnv := false
		hasExplicitUnvPi := false
		for _, p := range inv.Panes {
			if p.paneUnverified {
				hasExplicitUnv = true
			}
			if p.paneUnverifiedPi {
				hasExplicitUnvPi = true
			}
		}
		liveUnpinnedPanes := map[paneEndpointKey]bool{}
		for _, row := range inv.Windows {
			for _, pr := range row.Panes {
				if row.Instance != "" && pr.PaneID != "" && pr.Endpoint == "" && strings.Contains(pr.SessionID, "/") {
					liveUnpinnedPanes[paneEndpointKey{row.Instance, pr.PaneID, pr.SessionID}] = true
				}
			}
		}
		for _, p := range inv.Panes {
			if p.Location.Instance != "" && p.ID != "" {
				if p.Endpoint != "" && strings.Contains(p.SessionID, "/") {
					liveUpgradedEndpoints[paneEndpointKey{p.Location.Instance, p.ID, p.SessionID}] = p.Endpoint
				} else if p.Endpoint == "" && strings.Contains(p.SessionID, "/") {
					liveUnpinnedPanes[paneEndpointKey{p.Location.Instance, p.ID, p.SessionID}] = true
				} else if p.SessionID == "" && !p.Shell() && (!hasExplicitUnv || p.paneUnverified) {
					if p.paneUnverifiedIDs != "" {
						for uid := range strings.SplitSeq(p.paneUnverifiedIDs, "\x00") {
							if strings.Contains(uid, "/") && inv.unverifiedTags[uid] {
								liveUnpinnedPanes[paneEndpointKey{p.Location.Instance, p.ID, uid}] = true
							}
						}
					} else if strings.Contains(p.Tag, "/") && inv.unverifiedTags[p.Tag] {
						liveUnpinnedPanes[paneEndpointKey{p.Location.Instance, p.ID, p.Tag}] = true
					}
				}
			}
		}
		upgradedEndpointFor := func(instance, paneID, sessionID string) string {
			if instance == "" || paneID == "" || !strings.Contains(sessionID, "/") {
				return ""
			}
			return liveUpgradedEndpoints[paneEndpointKey{instance, paneID, sessionID}]
		}
		var liveUnpinnedFor func(instance string) func(string, string) bool
		if inv.Complete {
			liveUnpinnedFor = func(instance string) func(string, string) bool {
				return func(paneID, sessionID string) bool {
					if instance == "" || paneID == "" || !strings.Contains(sessionID, "/") {
						return false
					}
					return liveUnpinnedPanes[paneEndpointKey{instance, paneID, sessionID}]
				}
			}
		}
		for k, record := range records {
			before := len(record.Latest)
			record.Latest = slices.DeleteFunc(record.Latest, func(id string) bool {
				return observed[id] && !slices.Contains(inv.Windows[k].Latest, id)
			})
			recChanged := len(record.Latest) != before
			_, stillLive := inv.Windows[k]
			// Crash-safe occupancy invariant: on a complete snapshot of a live
			// mux server Instance, any window belonging to THAT SAME Instance
			// that disappeared was explicitly closed before any crash, so clear
			// its active Panes (while keeping Agents/Latest history). Records
			// from prior dead Instances are NEVER cleared — they remain frozen
			// as the crash-time snapshot for `ax restore`.
			if inv.Complete && record.Instance != "" && liveInstances[record.Instance] {
				if !stillLive && (len(record.Panes) > 0 || len(record.RestoredPanes) > 0) {
					var unpFn func(string, string) bool
					if liveUnpinnedFor != nil {
						unpFn = liveUnpinnedFor(record.Instance)
					}
					reconcileAgentEndpoints(&record.AgentEndpoints, &record.UnpinnedPanes, record.Panes, nil, nil, func(paneID, sessionID string) string {
						return upgradedEndpointFor(record.Instance, paneID, sessionID)
					}, unpFn)
					for _, pr := range record.Panes {
						if pr.Cwd != "" {
							dir := filepath.Clean(pr.Cwd)
							if !slices.Contains(record.Dirs, dir) {
								record.Dirs = append(record.Dirs, dir)
								slices.Sort(record.Dirs)
							}
						}
					}
					record.Panes = nil
					record.RestoredPanes = nil
					recChanged = true
				}
			}
			if !stillLive && record.Instance != "" && liveInstances[record.Instance] && len(record.UnpinnedPanes) > 0 {
				stillUnp := map[string]bool{}
				for _, pr := range record.Panes {
					if strings.Contains(pr.SessionID, "/") && pr.Endpoint == "" {
						stillUnp[pr.SessionID] = true
					}
				}
				var unpFn func(string, string) bool
				if liveUnpinnedFor != nil {
					unpFn = liveUnpinnedFor(record.Instance)
				}
				if resolveUpgradedUnpinned(&record.AgentEndpoints, &record.UnpinnedPanes, stillUnp, func(paneID, sessionID string) string {
					return upgradedEndpointFor(record.Instance, paneID, sessionID)
				}, unpFn) {
					recChanged = true
				}
			}
			if recChanged {
				records[k] = record
				changed = true
			}
		}
		for k, next := range inv.Windows {
			r, ok := records[k]
			nextPanes := clonePaneRecords(next.Panes)
			for i := range nextPanes {
				if nextPanes[i].Endpoint == "" && strings.Contains(nextPanes[i].SessionID, "/") {
					matchedEP := ""
					var matchedAt time.Time
					for _, old := range r.Panes {
						if old.Endpoint != "" && old.SessionID == nextPanes[i].SessionID &&
							((old.PaneID != "" && nextPanes[i].PaneID != "" && old.PaneID == nextPanes[i].PaneID) ||
								((old.PaneID == "" || nextPanes[i].PaneID == "") && old.PaneIndex == nextPanes[i].PaneIndex)) {
							matchedEP = old.Endpoint
							matchedAt = old.UpdatedAt
							if matchedAt.IsZero() {
								matchedAt = r.LastSeen
							}
							break
						}
					}
					if nextPanes[i].PaneID != "" {
						if ke, ok := knownEndpoints[paneEndpointKey{next.Instance, nextPanes[i].PaneID, nextPanes[i].SessionID}]; ok && ke.endpoint != "" {
							if matchedEP == "" || (!ke.at.IsZero() && !matchedAt.IsZero() && ke.at.After(matchedAt)) {
								matchedEP = ke.endpoint
							}
						}
					}
					if matchedEP != "" {
						nextPanes[i].Endpoint = matchedEP
					}
				}
			}
			var movedAgents []string
			if inv.Complete {
				candidates := make([]PaneRecord, 0, len(r.Panes))
				seenCandPane := map[string]bool{}
				for _, old := range r.Panes {
					candidates = append(candidates, old)
					if old.PaneID != "" {
						seenCandPane[old.PaneID] = true
					}
				}
				if next.Instance != "" && len(knownPanes) > 0 {
					for _, p := range inv.Panes {
						if p.Location.Key() != k || p.ID == "" || p.SessionID != "" || seenCandPane[p.ID] {
							continue
						}
						if kp, okP := knownPanes[paneIDKey{next.Instance, p.ID}]; okP {
							moved := kp.record
							moved.PaneIndex = p.PaneIndex
							candidates = append(candidates, moved)
							seenCandPane[p.ID] = true
						}
					}
				}
				if len(candidates) > 0 {
					findLiveRetainablePane := func(winKey string, old PaneRecord, isTagUnv, isPiCand bool) (Pane, bool) {
						for _, p := range inv.Panes {
							if p.Location.Key() != winKey || p.SessionID != "" {
								continue
							}
							if p.Shell() && !isStartingRestoreWrapper(p, old.SessionID) {
								continue
							}
							if old.PaneID != "" {
								if p.ID != old.PaneID {
									continue
								}
							} else if p.PaneIndex != old.PaneIndex {
								continue
							}
							if old.Endpoint != "" && strings.Contains(old.SessionID, "/") && p.Endpoint == old.Endpoint && p.foreignTag == old.SessionID {
								return p, true
							}
							if isPiCand {
								if hasExplicitUnvPi {
									if p.paneUnverifiedPi {
										return p, true
									}
								} else if !strings.Contains(p.Tag, "/") && (p.Agent == "" || isPiHarnessName(p.Agent, nil)) {
									return p, true
								}
							}
							if isTagUnv && paneMatchesUnverifiedSession(p, old.SessionID, inv.unverifiedTags, hasExplicitUnv) {
								return p, true
							}
						}
						return Pane{}, false
					}
					for idx, old := range candidates {
						if old.SessionID == "" {
							continue
						}
						occupiedOrPresent := false
						for _, np := range nextPanes {
							samePane := (old.PaneID != "" && np.PaneID != "" && np.PaneID == old.PaneID) ||
								((old.PaneID == "" || np.PaneID == "") && np.PaneIndex == old.PaneIndex)
							sameSessionSameEndpoint := np.SessionID == old.SessionID &&
								(old.Endpoint == "" || np.Endpoint == "" || np.Endpoint == old.Endpoint)
							if samePane || sameSessionSameEndpoint {
								occupiedOrPresent = true
								break
							}
						}
						if occupiedOrPresent {
							continue
						}
						isTagUnv := inv.unverifiedTags[old.SessionID]
						isPiCand := inv.unverifiedPi && !strings.Contains(old.SessionID, "/") && (old.Harness == "" || isPiHarnessName(old.Harness, nil))
						isForeign := old.Endpoint != "" && strings.Contains(old.SessionID, "/")
						if !isTagUnv && !isPiCand && !isForeign {
							continue
						}
						matchedPane, okMatch := findLiveRetainablePane(k, old, isTagUnv, isPiCand)
						if !okMatch {
							continue
						}
						retained := old
						if retained.PaneID != "" && matchedPane.ID == retained.PaneID {
							retained.PaneIndex = matchedPane.PaneIndex
						}
						nextPanes = append(nextPanes, retained)
						if idx >= len(r.Panes) {
							movedAgents = append(movedAgents, old.SessionID)
						}
					}
				}
				sortPaneRecords(nextPanes)
			} else if len(nextPanes) > 0 {
				mergedPanes := clonePaneRecords(r.Panes)
				for _, pr := range nextPanes {
					mergedPanes = upsertPaneRecord(mergedPanes, pr)
				}
				nextPanes = mergedPanes
			} else {
				nextPanes = r.Panes
			}
			hasSessions := len(r.Agents) > 0 || len(r.Latest) > 0 || len(r.Panes) > 0 || len(next.Agents) > 0 || len(next.Latest) > 0 || len(nextPanes) > 0
			if inv.Complete && !hasSessions {
				// Live empty containers come directly from the mux; do not
				// pollute persisted closed-Location history with plain shells.
				if ok {
					delete(records, k)
					changed = true
				}
				continue
			}
			before := len(r.Agents)
			for _, id := range next.Agents {
				if !slices.Contains(r.Agents, id) {
					r.Agents = append(r.Agents, id)
				}
			}
			for _, id := range movedAgents {
				if !slices.Contains(r.Agents, id) {
					r.Agents = append(r.Agents, id)
				}
			}
			dirsChanged := len(next.Dirs) > 0 && !slices.Equal(r.Dirs, next.Dirs)
			if dirsChanged {
				r.Dirs = next.Dirs
			}
			oldLatest := len(r.Latest)
			for _, id := range next.Latest {
				if !slices.Contains(r.Latest, id) {
					r.Latest = append(r.Latest, id)
				}
			}
			var unpFn func(string, string) bool
			if liveUnpinnedFor != nil {
				unpFn = liveUnpinnedFor(next.Instance)
			}
			epChanged := reconcileAgentEndpoints(&r.AgentEndpoints, &r.UnpinnedPanes, r.Panes, nextPanes, next.AgentEndpoints, func(paneID, sessionID string) string {
				return upgradedEndpointFor(next.Instance, paneID, sessionID)
			}, unpFn)
			panesChanged := !paneRecordsSemanticallyEqual(r.Panes, nextPanes)
			if panesChanged {
				for i := range nextPanes {
					if nextPanes[i].UpdatedAt.IsZero() {
						nextPanes[i].UpdatedAt = now
					}
				}
				r.Panes = nextPanes
			}
			winIdxChanged := (inv.Complete || next.WindowIndex > 0) && r.WindowIndex != next.WindowIndex
			if winIdxChanged {
				r.WindowIndex = next.WindowIndex
			}
			layoutChanged := next.WindowLayout != "" && r.WindowLayout != next.WindowLayout
			if layoutChanged {
				r.WindowLayout = next.WindowLayout
			}
			needTimestamp := r.LastSeen.IsZero() && (len(r.Panes) > 0 || len(r.Agents) > 0 || len(r.Latest) > 0)
			if !ok || r.Location != next.Location || before != len(r.Agents) || oldLatest != len(r.Latest) || dirsChanged || panesChanged || epChanged || winIdxChanged || layoutChanged || needTimestamp {
				r.Location = next.Location
				if panesChanged || !ok || r.LastSeen.IsZero() {
					if !next.LastSeen.IsZero() {
						r.LastSeen = next.LastSeen
					} else if len(r.Panes) > 0 || len(r.Agents) > 0 || len(r.Latest) > 0 {
						r.LastSeen = now
					}
				}
				records[k] = r
				changed = true
			}
		}
		if inv.Complete {
			keepParents := map[string]bool{}
			for k, r := range records {
				if len(r.Agents) > 0 || len(r.Latest) > 0 || len(r.Panes) > 0 {
					parent := r.Location
					parent.WindowID = ""
					keepParents[parent.Key()] = true
				} else if _, live := inv.Windows[k]; live {
					parent := r.Location
					parent.WindowID = ""
					keepParents[parent.Key()] = true
				}
			}
			for k, r := range records {
				if len(r.Agents) == 0 && len(r.Latest) == 0 && len(r.Panes) == 0 && !keepParents[k] {
					delete(records, k)
					changed = true
				}
			}
		}
		return changed
	})
	if err != nil {
		return nil, err
	}
	merged := make(map[string]LocationRecord, len(persisted)+len(inv.Windows))
	for k, r := range persisted {
		merged[k] = r
	}
	for k, next := range inv.Windows {
		if _, ok := merged[k]; !ok {
			merged[k] = next
		}
	}
	return merged, nil
}

func paneRecordTimestamp(pr PaneRecord, fallback time.Time) time.Time {
	if !pr.UpdatedAt.IsZero() {
		return pr.UpdatedAt
	}
	return fallback
}

func mergeMovedPaneRecords(dstPanes []PaneRecord, dstLastSeen time.Time, srcPanes []PaneRecord, srcLastSeen time.Time) []PaneRecord {
	merged := clonePaneRecords(dstPanes)
	for _, src := range srcPanes {
		idx := -1
		for i, existing := range merged {
			bothHavePaneID := src.PaneID != "" && existing.PaneID != ""
			if (bothHavePaneID && existing.PaneID == src.PaneID) ||
				(!bothHavePaneID && existing.PaneIndex == src.PaneIndex && existing.SessionID == src.SessionID) ||
				(existing.PaneID == "" && src.PaneID == "" && existing.PaneIndex == src.PaneIndex) ||
				(!bothHavePaneID && existing.SessionID == src.SessionID) {
				idx = i
				break
			}
		}
		if idx < 0 {
			merged = append(merged, src)
			continue
		}
		dst := merged[idx]
		srcTime := paneRecordTimestamp(src, srcLastSeen)
		dstTime := paneRecordTimestamp(dst, dstLastSeen)
		if srcTime.After(dstTime) {
			next := src
			if next.Harness == "" {
				next.Harness = dst.Harness
			}
			if next.Cwd == "" {
				next.Cwd = dst.Cwd
			}
			if next.Title == "" {
				next.Title = dst.Title
			}
			if next.Endpoint == "" && dst.SessionID == next.SessionID {
				next.Endpoint = dst.Endpoint
			}
			merged[idx] = next
		} else {
			if dst.Harness == "" {
				dst.Harness = src.Harness
			}
			if dst.Cwd == "" {
				dst.Cwd = src.Cwd
			}
			if dst.Title == "" {
				dst.Title = src.Title
			}
			if dst.Endpoint == "" && src.SessionID == dst.SessionID {
				dst.Endpoint = src.Endpoint
			}
			if dst.UpdatedAt.IsZero() {
				dst.UpdatedAt = src.UpdatedAt
			}
			merged[idx] = dst
		}
	}
	sortPaneRecords(merged)
	return merged
}

// tmux keeps @window when moving it to another session. Do not manufacture a
// closed copy at the old address. Follow only an unambiguous surviving link
// on the same server; a name match on a different server is not evidence.
func followMovedWindows(records, windows map[string]LocationRecord) bool {
	type window struct{ instance, id string }
	current := map[window]string{}
	for k, r := range windows {
		w := window{r.Instance, r.WindowID}
		if _, ok := current[w]; ok {
			current[w] = ""
		} else {
			current[w] = k
		}
	}
	changed := false
	recKeys := make([]string, 0, len(records))
	for k := range records {
		recKeys = append(recKeys, k)
	}
	slices.Sort(recKeys)
	for _, k := range recKeys {
		r := records[k]
		if _, ok := windows[k]; ok || r.Instance == "" || !r.IsTarget() {
			continue
		}
		dst := current[window{r.Instance, r.WindowID}]
		if dst == "" {
			continue
		}
		next := records[dst]
		next.Location = windows[dst].Location
		next.Agents = unionIDs(next.Agents, r.Agents)
		next.Latest = unionIDs(next.Latest, r.Latest)
		next.RestoredPanes = unionIDs(next.RestoredPanes, r.RestoredPanes)
		mergeAgentEndpoints(&next.AgentEndpoints, r.AgentEndpoints)
		mergeAgentEndpoints(&next.UnpinnedPanes, r.UnpinnedPanes)
		recordPaneEndpoints(&next.AgentEndpoints, r.Panes)
		if len(r.Panes) > 0 {
			if len(next.Panes) == 0 {
				next.Panes = clonePaneRecords(r.Panes)
			} else {
				next.Panes = mergeMovedPaneRecords(next.Panes, next.LastSeen, r.Panes, r.LastSeen)
			}
		}
		if next.LastSeen.IsZero() || r.LastSeen.After(next.LastSeen) {
			next.LastSeen = r.LastSeen
		}
		records[dst] = next
		delete(records, k)
		changed = true
	}
	return changed
}

func unionIDs(current, extra []string) []string {
	for _, id := range extra {
		if !slices.Contains(current, id) {
			current = append(current, id)
		}
	}
	return current
}

func ChangeLocation(backend Multiplexer, loc Location, verb, value string, dest Location) error {
	manager, ok := backend.(locationManager)
	if !ok {
		return fmt.Errorf("%T does not support editing locations", backend)
	}
	return manager.changeLocation(loc, verb, value, dest)
}

type locationManager interface {
	createLocation(Location, string) (Location, error)
	changeLocation(Location, string, string, Location) error
}

type LocationControls struct {
	ParentName, ChildName                                    string
	Reorder, Swap, Restore, DirectoryRecovery, NamedParentID bool
}

func (c LocationControls) NewPathLabel() string {
	return "New " + c.ParentName + " / " + c.ChildName + "…"
}

func Controls(backend string) LocationControls {
	switch backend {
	case "tern":
		return LocationControls{ParentName: "Tern session", ChildName: "tab"}
	case "herdr-app":
		return LocationControls{ParentName: "space", ChildName: "tab", Reorder: true, Restore: true}
	case "herdr":
		return LocationControls{ParentName: "workspace", ChildName: "tab", Reorder: true, Restore: true}
	case "zellij":
		return LocationControls{ParentName: "Zellij session", ChildName: "tab", Reorder: true, NamedParentID: true}
	case "tmux":
		return LocationControls{ParentName: "tmux session", ChildName: "window", Swap: true, Restore: true, DirectoryRecovery: true}
	case "composite":
		return LocationControls{ParentName: "Location", ChildName: "Target", Restore: true}
	default:
		if ctrl, ok := externalLocationControls(backend); ok {
			return ctrl
		}
		return LocationControls{}
	}
}

func (tmux) changeLocation(loc Location, verb, value string, dest Location) error {
	if loc.SessionID == "" {
		return fmt.Errorf("missing tmux session ID")
	}
	if _, err := tmuxDestination(loc); err != nil {
		return err
	}
	if verb == "move" || verb == "swap" {
		if _, err := tmuxDestination(dest); err != nil {
			return err
		}
	}
	target := loc.SessionID
	if loc.WindowID != "" {
		target += ":" + loc.WindowID
	}
	switch verb {
	case "rename":
		cmd := "rename-session"
		if loc.WindowID != "" {
			cmd = "rename-window"
		}
		return runTmux(cmd, "-t", target, "--", tmuxLiteralName(value))
	case "close":
		if loc.WindowID == "" {
			return runTmux("kill-session", "-t", target)
		}
		return runTmux("unlink-window", "-k", "-t", target)
	case "move":
		if loc.WindowID == "" || dest.SessionID == "" {
			return fmt.Errorf("missing tmux move source or destination")
		}
		return runTmux("move-window", "-d", "-s", target, "-t", dest.SessionID+":")
	case "swap":
		if loc.WindowID == "" || dest.SessionID == "" || dest.WindowID == "" {
			return fmt.Errorf("missing tmux swap source or destination")
		}
		return runTmux("swap-window", "-d", "-s", target, "-t", dest.SessionID+":"+dest.WindowID)
	}
	return fmt.Errorf("unsupported tmux location action %q", verb)
}

func (zellij) changeLocation(loc Location, verb, value string, _ Location) error {
	if loc.Instance != "" {
		return fmt.Errorf("location belongs to another multiplexer instance %q", loc.Instance)
	}
	if loc.Session == "" {
		return fmt.Errorf("missing Zellij session name")
	}
	var args []string
	switch verb {
	case "rename":
		if loc.WindowID == "" {
			args = []string{"action", "rename-session", "--", value}
		} else {
			args = []string{"action", "rename-tab-by-id", "--", loc.WindowID, value}
		}
	case "close":
		if loc.WindowID == "" {
			_, err := zellijOutput("", "kill-session", "--", loc.Session)
			return err
		}
		args = []string{"action", "close-tab-by-id", loc.WindowID}
	case "left", "right":
		if loc.WindowID == "" {
			return fmt.Errorf("select a Zellij tab to reorder")
		}
		args = []string{"action", "move-tab", "--tab-id", loc.WindowID, verb}
	default:
		return fmt.Errorf("unsupported location action %q", verb)
	}
	_, err := zellijOutput(loc.Session, args...)
	return err
}

func locationScope(backend string) string {
	if backend == "tern" {
		return currentTern().scope()
	}
	if backend == "herdr" {
		return currentHerdr().scope()
	}
	if backend == "herdr-app" {
		return "herdr-app:" + cmp.Or(os.Getenv("HC_SOCKET"), os.Getenv("HERDR_APP_HOME"))
	}
	if backend == "zellij" {
		return backend + ":" + os.Getenv("ZELLIJ_SOCKET_DIR")
	}
	socket := os.Getenv("TMUX")
	for range 2 {
		if n := strings.LastIndexByte(socket, ','); n >= 0 {
			socket = socket[:n]
		}
	}
	return backend + ":" + socket
}

// Finalize runs harness-layer pane identification (if registered) and indexes
// panes into the inventory's Windows map.
func (i *Inventory) Finalize(panes []Pane, names map[string]bool, harnesses []config.Harness) {
	for index, p := range panes {
		if p.PID > 0 {
			if launch, _, fresh := live.PiRouteStatus(p.PID); launch != "" && !fresh {
				i.unverifiedPi = true
				panes[index].paneUnverifiedPi = true
				panes[index].SessionID = ""
				continue
			}
		}
		if p.SessionID == "" {
			panes[index].SessionID = paneSessionIDForConfig(p, names, harnesses, true)
		}
	}
	IdentifyPanes(panes, harnesses)
	i.indexPanes(panes)
}

func (i *Inventory) indexPanes(panes []Pane) {
	i.Panes = panes
	for _, p := range panes {
		i.Associate(p, p.SessionID)
		if p.SessionID != "" && !isNativePaneID(p.SessionID) {
			i.RecordPaneBinding(p, p.SessionID, p.Agent, false, time.Time{})
		}
		if p.SessionID == "" && !IsOMPPane(p) && p.Tag != "" && !strings.Contains(p.Tag, "/") && p.Location.WindowID != "" {
			key := p.Location.Key()
			r := i.Windows[key]
			if !slices.Contains(r.Agents, p.Tag) {
				r.Agents = append(r.Agents, p.Tag)
				i.Windows[key] = r
			}
		}
	}
}

const tmuxLocationFormat = "#{pid}:#{start_time}\t#{session_id}\t#{session_name}\t#{window_id}\t#{window_name}"
const tmuxPaneDetailFormat = tmuxLocationFormat + "\t#{window_index}\t#{pane_index}\t#{pane_current_path}\t#{pane_title}\t#{socket_path}\t#{@ax_endpoint}"

func rememberPane(backend, owner, pane, agent string) {
	if agent == "" || pane == "" {
		return
	}
	if backend == "tmux" {
		if loc, detail, sock, err := tmuxPaneDetails(pane); err == nil {
			scope := locationScope("tmux")
			if sock != "" {
				scope = "tmux:" + sock
			}
			inv := Inventory{Scope: scope, Windows: map[string]LocationRecord{}}
			detail.Location = loc
			detail.ID = pane
			inv.RecordPaneBinding(detail, agent, "", false, time.Now().UTC())
			_, err = RememberLocations(inv)
			if err != nil {
				axlog.Printf("record pane location: %v", err)
			}
			return
		}
	}
	loc, err := paneLocation(backend, owner, pane)
	if err == nil {
		inv := Inventory{Scope: locationScope(backend), Windows: map[string]LocationRecord{}}
		inv.add(loc, agent)
		_, err = RememberLocations(inv)
	}
	if err != nil {
		axlog.Printf("record pane location: %v", err)
	}
}

func tmuxPaneDetails(pane string) (Location, Pane, string, error) {
	data, err := tmuxOutput("display-message", "-p", "-t", pane, tmuxPaneDetailFormat)
	if err != nil {
		return Location{}, Pane{}, "", err
	}
	f := strings.SplitN(data, "\t", 11)
	if len(f) < 5 {
		return Location{}, Pane{}, "", fmt.Errorf("tmux location no longer exists")
	}
	loc, err := parseTmuxLocation(strings.Join(f[:5], "\t"))
	if err != nil {
		return Location{}, Pane{}, "", err
	}
	p := Pane{Location: loc, ID: pane}
	var sock string
	if len(f) >= 6 {
		p.WindowIndex, _ = strconv.Atoi(f[5])
	}
	if len(f) >= 7 {
		p.PaneIndex, _ = strconv.Atoi(f[6])
	}
	if len(f) >= 8 {
		p.Cwd = f[7]
	}
	if len(f) >= 9 {
		p.Title = f[8]
	}
	if len(f) >= 10 {
		sock = strings.TrimSpace(f[9])
	}
	if len(f) >= 11 {
		p.Endpoint = strings.TrimSpace(f[10])
	}
	return loc, p, sock, nil
}

type paneTracker interface {
	currentPane() string
	rememberCurrent(string, int) error
}

func (tmux) currentPane() string    { return os.Getenv("TMUX_PANE") }
func (desktop) currentPane() string { return os.Getenv("HC_TERMINAL_ID") }
func (zellij) currentPane() string {
	owner, pane := os.Getenv("ZELLIJ_SESSION_NAME"), os.Getenv("ZELLIJ_PANE_ID")
	if owner == "" || pane == "" {
		return ""
	}
	return owner + "/terminal_" + strings.TrimPrefix(pane, "terminal_")
}

func RememberCurrentPane(agent string, execPID int) {
	m := New("")
	if t, ok := m.(paneTracker); ok && m.Active() && agent != "" {
		if err := t.rememberCurrent(agent, execPID); err != nil {
			axlog.Printf("record pane identity: %v", err)
		}
	}
}

func (t tmux) rememberCurrent(agent string, _ int) error {
	rememberPane("tmux", "", t.currentPane(), agent)
	return nil
}

func (zellij) rememberCurrent(agent string, _ int) error {
	rememberPane("zellij", os.Getenv("ZELLIJ_SESSION_NAME"), strings.TrimPrefix(os.Getenv("ZELLIJ_PANE_ID"), "terminal_"), agent)
	return nil
}

func (h herdr) rememberCurrent(agent string, _ int) error {
	pane := h.currentPane()
	if pane == "" {
		return nil
	}
	err := h.tag(pane, agent)
	rememberPane("herdr", "", pane, agent)
	return err
}

func paneLocation(backend, owner, pane string) (Location, error) {
	if backend == "herdr" {
		h := currentHerdr()
		snap, err := h.snapshot()
		if err != nil {
			return Location{}, err
		}
		for _, p := range snap.Panes {
			if p.ID == pane {
				loc := Location{Instance: h.socket, SessionID: p.Workspace, WindowID: p.Tab}
				if record, ok := h.locations(snap).Windows[loc.Key()]; ok {
					return record.Location, nil
				}
				break
			}
		}
		return Location{}, fmt.Errorf("Herdr pane %s no longer exists", pane)
	}
	if backend == "tmux" {
		data, err := tmuxOutput("display-message", "-p", "-t", pane, tmuxLocationFormat)
		if err != nil {
			return Location{}, err
		}
		return parseTmuxLocation(data)
	} else {
		rows, err := zellijPanes(owner)
		if err != nil {
			return Location{}, err
		}
		for _, p := range rows {
			if !p.Plugin && strconv.Itoa(p.ID) == strings.TrimPrefix(pane, "terminal_") {
				return zellijLocation(owner, p), nil
			}
		}
	}
	return Location{}, fmt.Errorf("pane %s no longer exists", pane)
}

func zellijLocation(name string, p zellijPane) Location {
	return Location{SessionID: name, Session: name, WindowID: strconv.Itoa(p.TabID), Window: p.TabName}
}
