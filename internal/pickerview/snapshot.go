package pickerview

import (
	"cmp"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/agentswitch-org/ax/internal/adopt"
	"github.com/agentswitch-org/ax/internal/axql"
	"github.com/agentswitch-org/ax/internal/models"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/state"
	"github.com/agentswitch-org/ax/internal/view"
)

// Scope constrains snapshot visibility. No preset or whole SELECT view can
// broaden past Scope.
type Scope struct {
	Host      string // "" = all hosts, "local" = local only, "<peer>" = single peer
	Mux       string // "" = all muxes, otherwise single mux backend name
	LocalOnly bool   // true = reject remote peer scopes explicitly
}

// Normalize validates and canonicalizes s.
func (s Scope) Normalize() (Scope, error) {
	out := Scope{
		Host:      strings.TrimSpace(s.Host),
		Mux:       strings.ToLower(strings.TrimSpace(s.Mux)),
		LocalOnly: s.LocalOnly,
	}
	if strings.EqualFold(out.Host, "local") {
		out.Host = "local"
	}
	if out.LocalOnly && out.Host != "" && out.Host != "local" {
		return Scope{}, fmt.Errorf("%w: cannot target remote host %q in local-only mode", ErrInvalidScope, out.Host)
	}
	if out.LocalOnly && out.Host == "" {
		out.Host = "local"
	}
	return out, nil
}

func (s Scope) allowsHost(host string) bool {
	if s.Host == "" {
		return true
	}
	if s.Host == "local" {
		return host == ""
	}
	return host == s.Host
}

// LocationInput describes one live or remembered Location for in-memory
// snapshot construction.
type LocationInput struct {
	Location     mux.Location
	Host         string // "" for local, peer alias for remote
	Mux          string // optional override; inferred from Location.Instance/MuxScope if empty
	Live         bool
	Origin       bool
	ShellOnly    bool
	PaneCount    int
	HasPaneCount bool // disambiguates observed 0 from SQL NULL
	WindowIndex  int
	HasWindowIdx bool
	SessionCount int // < 0 computes distinct live/remembered count automatically
	Agents       []string
	Dirs         []string
	UpdatedAt    time.Time
}

// HostInput describes one host entry from in-memory picker or service state.
type HostInput struct {
	Name       string // display alias or "local"
	RawAlias   string // "" for local, raw peer alias for remote
	Key        string // optional opaque key (computed deterministically if empty)
	Status     string // "local", "online", "disconnected", "never_seen", "unverified", or view.Host*
	Configured bool
	FirstSeen  time.Time
	LastSeen   time.Time
}

// PaneInput describes one eligible live non-agent pane (picker-local ONLY).
// Command bodies (mux.Pane.Start, rawCmd, argv, screen, PID, TTY) are never
// accepted or exposed.
type PaneInput struct {
	Key            string // synthetic proc-* picker key
	Process        string // normalized executable basename only
	Title          string // sanitized display title
	Dir            string
	DirExists      bool
	HasDirExists   bool
	Mux            string
	LocationPath   string
	RawLocationKey string
	UpdatedAt      time.Time
	RowIndex       int // optional index into SnapshotInput.Sessions (-1 if standalone)
}

// SnapshotInput supplies pure in-memory picker or service state for building an
// immutable, zero-I/O, side-effect-free LiveSnapshot.
type SnapshotInput struct {
	Now                   time.Time
	Scope                 Scope
	MuxScope              string // e.g. Inventory.Scope ("tmux:...", "composite:...")
	Sessions              []session.Session
	Meta                  map[string]view.RowMeta
	Models                models.DB
	DismissedSessions     map[string]bool     // picker keys to exclude
	PreSaveKeys           map[string]string   // native picker handle -> verified Pi/OMP UUID
	SessionLocationKeys   map[string][]string // picker session key -> ALL verified live concrete raw Location keys (many:many)
	PreferredLocationKeys map[string]string   // picker session key -> preferred live raw Location key
	NonAgentPanes         map[string]mux.Pane // optional backing mux.Pane for s.NonAgent rows
	Panes                 []PaneInput         // optional explicit non-agent panes (deduped with s.NonAgent rows)
	Locations             []LocationInput     // concrete and/or parent locations (missing parents auto-synthesized)
	Hosts                 []HostInput
}

// SessionIdentity preserves exact live correlation between picker rows and AXQL
// Session rows (including live pre-save Pi/OMP native handles).
type SessionIdentity struct {
	PickerKey    string // exact key in picker (id, host/id, or pane-... pre-save handle)
	AXQLKey      string // canonical AXQL key (verified UUID for pre-save, else PickerKey)
	SessionID    string // canonical unqualified Session ID
	Host         string // "" locally, peer alias remotely
	PreSaveKey   string // non-empty when PickerKey is native handle mapped to verified UUID
	RowIndex     int    // 0-based index into SnapshotInput.Sessions (-1 if unavailable)
	Live         bool
	Archived     bool
	ObservedOnly bool
	LocationKeys []string // verified live raw concrete Location keys (many:many)
	LocationAXQL []string // corresponding opaque loc:<hex> keys (many:many)
}

// LocationIdentity preserves exact live correlation between Locations tree rows
// and AXQL locations rows.
type LocationIdentity struct {
	RawKey        string // mux.Location.Key()
	ParentRawKey  string // mux.Location.ParentKey()
	AXQLKey       string // opaque loc:<hex> matching locations.id
	ParentAXQLKey string // opaque loc:<hex> matching locations.parent_location_id
	Host          string
	Mux           string
	Path          string
	Name          string
	Kind          string // "parent" or "concrete"
	Live          bool
	Remote        bool
	RowIndex      int // index into SnapshotInput.Locations (-1 if synthesized parent)
}

// HostIdentity preserves correlation for hosts rows.
type HostIdentity struct {
	Name       string
	RawAlias   string
	AXQLKey    string
	Status     string
	Configured bool
	RowIndex   int
}

// PaneIdentity preserves exact live correlation for picker-local non-agent panes.
type PaneIdentity struct {
	PickerKey       string // synthetic proc-* key
	AXQLKey         string // same proc-* key
	Process         string // basename only, no command body
	Shell           bool
	Mux             string
	RawLocationKey  string
	LocationAXQLKey string
	RowIndex        int // index into SnapshotInput.Sessions when sourced from Sessions (-1 otherwise)
}

// LiveSnapshot is an immutable, concurrency-safe, zero-I/O in-memory snapshot
// backed by a reusable *axql.Snapshot plus exact live identity and many:many
// tree membership indexes.
type LiveSnapshot struct {
	now      time.Time
	scope    Scope
	axqlSnap *axql.Snapshot
	frozen   axql.SnapshotInput

	// Live identity indexes.
	sessionsByKey   map[string]*SessionIdentity // indexed by PickerKey and AXQLKey
	locationsByAXQL map[string]*LocationIdentity
	locationsByRaw  map[string][]*LocationIdentity // raw mux.Location.Key() -> matching identities
	parentChildren  map[string][]string            // parent AXQLKey -> child concrete AXQLKeys
	hostsByAXQL     map[string]*HostIdentity
	panesByKey      map[string]*PaneIdentity

	// Many:many verified live attachments vs display-only local observed associations.
	sessToLocAXQL map[string][]string // PickerKey/AXQLKey -> verified concrete location AXQLKeys
	locToSess     map[string][]string // concrete or parent location AXQLKey -> verified PickerKeys
	obsLocToSess  map[string][]string // concrete or parent location AXQLKey -> local observed-only PickerKeys
	locToPanes    map[string][]string // concrete or parent location AXQLKey -> Pane PickerKeys
}

// Now returns the pinned UTC clock of this snapshot.
func (s *LiveSnapshot) Now() time.Time {
	if s == nil {
		return time.Time{}
	}
	return s.now
}

// Scope returns the normalized host/mux/local-only scope enforced by this snapshot.
func (s *LiveSnapshot) Scope() Scope {
	if s == nil {
		return Scope{}
	}
	return s.scope
}

// AXQLSnapshot exposes the underlying immutable *axql.Snapshot for reuse.
func (s *LiveSnapshot) AXQLSnapshot() *axql.Snapshot {
	if s == nil {
		return nil
	}
	return s.axqlSnap
}

// SessionByKey resolves a live SessionIdentity by either PickerKey or AXQLKey.
func (s *LiveSnapshot) SessionByKey(key string) (*SessionIdentity, bool) {
	if s == nil {
		return nil, false
	}
	id, ok := s.sessionsByKey[key]
	return id, ok
}

// LocationByKey resolves a LocationIdentity by opaque AXQLKey (loc:<hex>) or
// unambiguous raw mux.Location.Key().
func (s *LiveSnapshot) LocationByKey(key string) (*LocationIdentity, bool) {
	if s == nil || key == "" {
		return nil, false
	}
	if loc, ok := s.locationsByAXQL[key]; ok {
		return loc, true
	}
	if list := s.locationsByRaw[key]; len(list) == 1 {
		return list[0], true
	}
	return nil, false
}

// SessionLocations returns all verified live concrete Locations attached to a
// session (many:many), accepting either PickerKey or AXQLKey.
func (s *LiveSnapshot) SessionLocations(sessionKey string) []LocationIdentity {
	if s == nil || sessionKey == "" {
		return nil
	}
	locKeys := s.sessToLocAXQL[sessionKey]
	if len(locKeys) == 0 {
		return nil
	}
	out := make([]LocationIdentity, 0, len(locKeys))
	for _, lk := range locKeys {
		if loc, ok := s.locationsByAXQL[lk]; ok {
			out = append(out, *loc)
		}
	}
	return out
}

// LocationSessions returns all verified live Sessions attached to locationKey
// (concrete or parent; raw mux.Location.Key or opaque loc:<hex>).
func (s *LiveSnapshot) LocationSessions(locationKey string) []SessionIdentity {
	if s == nil || locationKey == "" {
		return nil
	}
	resolved := s.resolveLocationAXQLKeys([]string{locationKey})
	if len(resolved) == 0 {
		return nil
	}
	seen := map[string]bool{}
	var out []SessionIdentity
	for _, lk := range resolved {
		for _, pk := range s.locToSess[lk] {
			if seen[pk] {
				continue
			}
			seen[pk] = true
			if id, ok := s.sessionsByKey[pk]; ok {
				out = append(out, *id)
			}
		}
	}
	return out
}

// SessionsAtLocations returns the set of session PickerKeys (and AXQLKeys)
// attached to any of locationKeys (concrete or parent; raw or opaque loc:<hex>)
// via many:many session_locations, unioned with optional extraSessionKeys
// (e.g. remembered closed-location history).
func (s *LiveSnapshot) SessionsAtLocations(locationKeys, extraSessionKeys []string) map[string]bool {
	out := map[string]bool{}
	if s == nil {
		return out
	}
	for _, lk := range s.resolveLocationAXQLKeys(locationKeys) {
		for _, pk := range s.locToSess[lk] {
			out[pk] = true
			if id, ok := s.sessionsByKey[pk]; ok && id.AXQLKey != "" {
				out[id.AXQLKey] = true
			}
		}
		for _, pk := range s.obsLocToSess[lk] {
			out[pk] = true
			if id, ok := s.sessionsByKey[pk]; ok && id.AXQLKey != "" {
				out[id.AXQLKey] = true
			}
		}
	}
	for _, ek := range extraSessionKeys {
		if ek == "" {
			continue
		}
		// Only admit validated, in-scope, non-ambiguous Sessions.
		if id, ok := s.sessionsByKey[ek]; ok {
			out[id.PickerKey] = true
			if id.AXQLKey != "" {
				out[id.AXQLKey] = true
			}
		}
	}
	return out
}

// PanesAtLocations returns the set of non-agent pane PickerKeys located at any
// of locationKeys (concrete or parent; raw or opaque loc:<hex>).
func (s *LiveSnapshot) PanesAtLocations(locationKeys []string) map[string]bool {
	out := map[string]bool{}
	if s == nil {
		return out
	}
	for _, lk := range s.resolveLocationAXQLKeys(locationKeys) {
		for _, pk := range s.locToPanes[lk] {
			out[pk] = true
		}
	}
	return out
}

func (s *LiveSnapshot) resolveLocationAXQLKeys(keys []string) []string {
	if s == nil || len(keys) == 0 {
		return nil
	}
	seen := map[string]bool{}
	var out []string
	add := func(axqlKey string) {
		if axqlKey == "" || seen[axqlKey] {
			return
		}
		seen[axqlKey] = true
		out = append(out, axqlKey)
		// Expand parent locations to all concrete children for tree membership.
		for _, child := range s.parentChildren[axqlKey] {
			if !seen[child] {
				seen[child] = true
				out = append(out, child)
			}
		}
	}
	for _, k := range keys {
		if k == "" {
			continue
		}
		if _, ok := s.locationsByAXQL[k]; ok {
			add(k)
			continue
		}
		if locs := s.locationsByRaw[k]; len(locs) > 0 {
			var matched []*LocationIdentity
			for _, loc := range locs {
				if s.scope.allowsHost(loc.Host) {
					matched = append(matched, loc)
				}
			}
			// Never collapse an ambiguous cross-host raw key across multiple hosts.
			if len(matched) == 1 {
				add(matched[0].AXQLKey)
			}
		}
	}
	return out
}

// BuildSnapshot constructs a pure in-memory, immutable LiveSnapshot from
// live picker or service inputs with zero disk I/O, zero transcript reads,
// and zero side effects.
func BuildSnapshot(in SnapshotInput) (*LiveSnapshot, error) {
	scope, err := in.Scope.Normalize()
	if err != nil {
		return nil, err
	}
	now := in.Now.UTC()
	if in.Now.IsZero() {
		now = time.Now().UTC()
	}

	snap := &LiveSnapshot{
		now:             now,
		scope:           scope,
		sessionsByKey:   map[string]*SessionIdentity{},
		locationsByAXQL: map[string]*LocationIdentity{},
		locationsByRaw:  map[string][]*LocationIdentity{},
		parentChildren:  map[string][]string{},
		hostsByAXQL:     map[string]*HostIdentity{},
		panesByKey:      map[string]*PaneIdentity{},
		sessToLocAXQL:   map[string][]string{},
		locToSess:       map[string][]string{},
		obsLocToSess:    map[string][]string{},
		locToPanes:      map[string][]string{},
	}

	// Step 1: Collect and normalize in-scope Locations (synthesizing missing parents).
	type locEntry struct {
		in       LocationInput
		id       LocationIdentity
		rawKey   string
		parentK  string
		muxName  string
		axqlKey  string
		parentAK string
	}
	locByAXQL := map[string]*locEntry{}
	var locOrder []string

	addLoc := func(li LocationInput, rowIdx int) {
		if !scope.allowsHost(li.Host) {
			return
		}
		rawKey := li.Location.Key()
		if rawKey == "" {
			return
		}
		muxName := cmp.Or(strings.ToLower(strings.TrimSpace(li.Mux)), inferMuxName(in.MuxScope, li.Host, li.Location.Instance))
		if scope.Mux != "" && muxName != scope.Mux {
			return
		}
		axqlKey := axql.OpaqueLocationKey(li.Host, rawKey)
		if axqlKey == "" {
			return
		}
		kind := axql.LocationKindParent
		parentRaw := ""
		parentAXQL := ""
		if li.Location.SessionID != "" && li.Location.WindowID != "" {
			kind = axql.LocationKindConcrete
			parentRaw = mux.Location{Instance: li.Location.Instance, SessionID: li.Location.SessionID}.Key()
			parentAXQL = axql.OpaqueLocationKey(li.Host, parentRaw)
		}
		if existing, exists := locByAXQL[axqlKey]; exists {
			// Prefer live concrete/parent data over a previously synthesized parent.
			if existing.id.RowIndex < 0 && rowIdx >= 0 {
				existing.in = li
				existing.id.RowIndex = rowIdx
				existing.id.Live = existing.id.Live || li.Live
			} else if li.Live && !existing.id.Live {
				existing.in.Live = true
				existing.id.Live = true
			}
			return
		}
		path := li.Location.DisplayPath()
		name := li.Location.DisplayName()
		if kind == axql.LocationKindParent {
			parentLoc := li.Location
			parentLoc.WindowID, parentLoc.Window = "", ""
			name = parentLoc.DisplayName()
			path = name
		}
		entry := &locEntry{
			in:       li,
			rawKey:   rawKey,
			parentK:  parentRaw,
			muxName:  muxName,
			axqlKey:  axqlKey,
			parentAK: parentAXQL,
			id: LocationIdentity{
				RawKey:        rawKey,
				ParentRawKey:  parentRaw,
				AXQLKey:       axqlKey,
				ParentAXQLKey: parentAXQL,
				Host:          li.Host,
				Mux:           muxName,
				Path:          path,
				Name:          name,
				Kind:          kind,
				Live:          li.Live,
				Remote:        li.Host != "",
				RowIndex:      rowIdx,
			},
		}
		locByAXQL[axqlKey] = entry
		locOrder = append(locOrder, axqlKey)
	}

	for i, li := range in.Locations {
		addLoc(li, i)
	}
	// Auto-synthesize parent Location rows for any concrete Location whose parent wasn't provided.
	for _, ak := range slices.Clone(locOrder) {
		e := locByAXQL[ak]
		if e.id.Kind != axql.LocationKindConcrete || e.parentAK == "" {
			continue
		}
		if _, hasParent := locByAXQL[e.parentAK]; !hasParent {
			parentLoc := e.in.Location
			parentLoc.WindowID, parentLoc.Window = "", ""
			addLoc(LocationInput{
				Location:     parentLoc,
				Host:         e.in.Host,
				Mux:          e.muxName,
				Live:         e.in.Live,
				SessionCount: -1,
				UpdatedAt:    e.in.UpdatedAt,
			}, -1)
		} else if e.in.Live && !locByAXQL[e.parentAK].id.Live {
			locByAXQL[e.parentAK].id.Live = true
			locByAXQL[e.parentAK].in.Live = true
		}
	}
	for _, ak := range locOrder {
		e := locByAXQL[ak]
		idCopy := e.id
		snap.locationsByAXQL[ak] = &idCopy
		snap.locationsByRaw[e.rawKey] = append(snap.locationsByRaw[e.rawKey], &idCopy)
		if e.id.Kind == axql.LocationKindConcrete && e.parentAK != "" {
			snap.parentChildren[e.parentAK] = append(snap.parentChildren[e.parentAK], ak)
		}
	}

	// Step 2: Build Sessions, many:many SessionLocations, and route s.NonAgent rows to Panes.
	type pendingPane struct {
		pane PaneInput
	}
	var pendingPanes []pendingPane
	seenPaneKey := map[string]bool{}

	liveSessByLoc := map[string]map[string]struct{}{}
	addLiveLocSess := func(locAXQL, sessAXQL, sessPickerKey string) {
		if locAXQL == "" || sessAXQL == "" {
			return
		}
		set := liveSessByLoc[locAXQL]
		if set == nil {
			set = map[string]struct{}{}
			liveSessByLoc[locAXQL] = set
		}
		if _, dup := set[sessAXQL]; !dup {
			set[sessAXQL] = struct{}{}
			snap.locToSess[locAXQL] = append(snap.locToSess[locAXQL], sessPickerKey)
		}
		if loc := snap.locationsByAXQL[locAXQL]; loc != nil && loc.ParentAXQLKey != "" {
			pset := liveSessByLoc[loc.ParentAXQLKey]
			if pset == nil {
				pset = map[string]struct{}{}
				liveSessByLoc[loc.ParentAXQLKey] = pset
			}
			if _, dup := pset[sessAXQL]; !dup {
				pset[sessAXQL] = struct{}{}
				snap.locToSess[loc.ParentAXQLKey] = append(snap.locToSess[loc.ParentAXQLKey], sessPickerKey)
			}
		}
	}

	var (
		sessRows    []axql.Row
		sessRefs    []any
		locRows     []axql.Row
		locRefs     []any
		hostRows    []axql.Row
		hostRefs    []any
		sessLocRows []axql.Row
		locOccRows  []axql.Row
		hostSumRows []axql.Row
		paneRows    []axql.Row
		paneRefs    []any
	)

	// Pre-scan candidate sessions so every occurrence of a duplicate or
	// ambiguous identity fails closed regardless of input order or harness
	// (matching service.uniqueAXQLSessionRecords).
	pickerKeyCounts := make(map[string]int, len(in.Sessions))
	axqlKeyCounts := make(map[string]int, len(in.Sessions))
	localIDCounts := make(map[string]int, len(in.Sessions))
	for rowIdx := range in.Sessions {
		s := &in.Sessions[rowIdx]
		if s.NonAgent || adopt.IsNonAgentID(s.ID) {
			continue
		}
		pickerKey := session.Key(*s)
		if pickerKey == "" || in.DismissedSessions[pickerKey] || !scope.allowsHost(s.Host) {
			continue
		}
		axqlKey := pickerKey
		sessID := s.ID
		if s.Host == "" && in.PreSaveKeys != nil {
			if id := in.PreSaveKeys[pickerKey]; id != "" && id != pickerKey {
				axqlKey = id
				sessID = id
			}
		}
		pickerKeyCounts[pickerKey]++
		axqlKeyCounts[axqlKey]++
		if s.Host == "" {
			localIDCounts[sessID]++
		}
	}

	seenSessLocKey := map[string]bool{}
	sessCountByHost := map[string]int64{}
	liveSessCountByHost := map[string]int64{}

	for rowIdx := range in.Sessions {
		s := &in.Sessions[rowIdx]
		pickerKey := session.Key(*s)
		if in.DismissedSessions[pickerKey] {
			continue
		}

		// Non-agent panes NEVER enter EntitySessions; route to picker-local EntityPanes.
		if s.NonAgent || adopt.IsNonAgentID(s.ID) {
			if s.Host == "" && scope.allowsHost("") && !seenPaneKey[pickerKey] {
				rm := in.Meta[pickerKey]
				pn := paneInputFromSession(s, rm, in.NonAgentPanes[pickerKey], in.MuxScope, rowIdx)
				if scope.Mux == "" || pn.Mux == scope.Mux {
					seenPaneKey[pickerKey] = true
					pendingPanes = append(pendingPanes, pendingPane{pane: pn})
				}
			}
			continue
		}

		if !scope.allowsHost(s.Host) {
			continue
		}

		rm := in.Meta[pickerKey]
		preSave := ""
		if s.Host == "" && in.PreSaveKeys != nil {
			if id := in.PreSaveKeys[pickerKey]; id != "" && id != pickerKey {
				preSave = id
			}
		}
		axqlKey := pickerKey
		sessID := s.ID
		if preSave != "" {
			axqlKey = preSave
			sessID = preSave
		}
		if pickerKey == "" || axqlKey == "" ||
			pickerKeyCounts[pickerKey] > 1 ||
			axqlKeyCounts[axqlKey] > 1 ||
			(s.Host == "" && localIDCounts[sessID] > 1) {
			continue
		}

		isLive := rm.State == state.Live
		observedOnly := s.ObservedOnly

		// Verified live concrete Location keys (many:many). Only keys backed by
		// an in-scope live concrete Location on the exact same host may enter
		// session_locations or verified membership; missing, stale/closed,
		// parent, or cross-host keys are rejected.
		var rawLocKeys []string
		hasInputLocs := isLive && !observedOnly && in.SessionLocationKeys != nil && len(in.SessionLocationKeys[pickerKey]) > 0
		if hasInputLocs {
			for _, rk := range in.SessionLocationKeys[pickerKey] {
				if rk == "" {
					continue
				}
				ak := axql.OpaqueLocationKey(s.Host, rk)
				loc := snap.locationsByAXQL[ak]
				if loc == nil || !loc.Live || loc.Kind != axql.LocationKindConcrete || loc.Host != s.Host {
					continue
				}
				if !slices.Contains(rawLocKeys, rk) {
					rawLocKeys = append(rawLocKeys, rk)
				}
			}
		}

		// Enforce Scope.Mux: keep sessions with at least one verified attachment
		// in Scope.Mux, or (when unattached/observed without missing/other-mux
		// input attachments) matching representative mux.
		repMux := strings.ToLower(cmp.Or(rm.Mux, s.Mux))
		if scope.Mux != "" && len(rawLocKeys) == 0 && (hasInputLocs || repMux != scope.Mux) {
			continue
		}

		// Resolve preferred & representative verified concrete keys.
		prefRaw := ""
		if in.PreferredLocationKeys != nil {
			if cand := in.PreferredLocationKeys[pickerKey]; cand != "" && slices.Contains(rawLocKeys, cand) {
				prefRaw = cand
			}
		}
		repRaw := prefRaw
		if repRaw == "" && rm.LocationKey != "" && slices.Contains(rawLocKeys, rm.LocationKey) {
			repRaw = rm.LocationKey
		}
		if repRaw == "" && len(rawLocKeys) > 0 {
			repRaw = rawLocKeys[0]
		}

		locAXQLKeys := make([]string, 0, len(rawLocKeys))
		for _, rk := range rawLocKeys {
			ak := axql.OpaqueLocationKey(s.Host, rk)
			if ak == "" {
				continue
			}
			locAXQLKeys = append(locAXQLKeys, ak)
			addLiveLocSess(ak, axqlKey, pickerKey)

			slKey := axql.OpaqueSessionLocationKey(axqlKey, ak)
			if slKey != "" && !seenSessLocKey[slKey] {
				seenSessLocKey[slKey] = true
				slRow := axql.Row{
					axql.SessionLocationFieldID:             slKey,
					axql.SessionLocationFieldSessionID:      axqlKey,
					axql.SessionLocationFieldLocationID:     ak,
					axql.SessionLocationFieldPreferred:      prefRaw != "" && rk == prefRaw,
					axql.SessionLocationFieldRepresentative: repRaw != "" && rk == repRaw,
				}
				setOptString(slRow, axql.SessionLocationFieldHost, s.Host)
				sessLocRows = append(sessLocRows, slRow)
			}
		}

		// Live local journal-backed observed-only views retain their display
		// association separately (and set sessions.location_id when backed by
		// a live local concrete Location), never entering verified
		// session_locations, SessionLocations, or LocationSessions.
		obsLocAXQL := ""
		if len(locAXQLKeys) == 0 && isLive && s.Host == "" && observedOnly && rm.LocationKey != "" {
			cand := axql.OpaqueLocationKey("", rm.LocationKey)
			if loc := snap.locationsByAXQL[cand]; loc != nil && loc.Live && loc.Kind == axql.LocationKindConcrete && loc.Host == "" {
				obsLocAXQL = cand
				snap.obsLocToSess[obsLocAXQL] = append(snap.obsLocToSess[obsLocAXQL], pickerKey)
				if loc.ParentAXQLKey != "" {
					snap.obsLocToSess[loc.ParentAXQLKey] = append(snap.obsLocToSess[loc.ParentAXQLKey], pickerKey)
				}
			}
		}

		if len(locAXQLKeys) > 0 {
			snap.sessToLocAXQL[pickerKey] = locAXQLKeys
			if axqlKey != pickerKey {
				snap.sessToLocAXQL[axqlKey] = locAXQLKeys
			}
		}

		ident := &SessionIdentity{
			PickerKey:    pickerKey,
			AXQLKey:      axqlKey,
			SessionID:    sessID,
			Host:         s.Host,
			PreSaveKey:   preSave,
			RowIndex:     rowIdx,
			Live:         isLive,
			Archived:     s.Archived || rm.Archived,
			ObservedOnly: observedOnly,
			LocationKeys: rawLocKeys,
			LocationAXQL: locAXQLKeys,
		}
		snap.sessionsByKey[pickerKey] = ident
		if axqlKey != pickerKey {
			snap.sessionsByKey[axqlKey] = ident
		}

		row := buildSessionAXQLRow(s, rm, in.Models, ident, repRaw, prefRaw, obsLocAXQL)
		sessRows = append(sessRows, row)
		sessRefs = append(sessRefs, ident)

		sessCountByHost[s.Host]++
		if isLive {
			liveSessCountByHost[s.Host]++
		}
	}

	// Deterministic sort on session_locations (matching service/axql_snapshot.go).
	slices.SortFunc(sessLocRows, func(a, b axql.Row) int {
		aSK, _ := a[axql.SessionLocationFieldSessionID].(string)
		bSK, _ := b[axql.SessionLocationFieldSessionID].(string)
		aLK, _ := a[axql.SessionLocationFieldLocationID].(string)
		bLK, _ := b[axql.SessionLocationFieldLocationID].(string)
		return cmp.Or(strings.Compare(aSK, bSK), strings.Compare(aLK, bLK))
	})

	// Step 3: Append any explicit in.Panes (local-only, no command bodies).
	if scope.allowsHost("") {
		for _, pn := range in.Panes {
			if pn.Key == "" || seenPaneKey[pn.Key] || in.DismissedSessions[pn.Key] {
				continue
			}
			pn.Mux = strings.ToLower(strings.TrimSpace(pn.Mux))
			if scope.Mux != "" && pn.Mux != scope.Mux {
				continue
			}
			seenPaneKey[pn.Key] = true
			pendingPanes = append(pendingPanes, pendingPane{pane: pn})
		}
	}
	for _, pp := range pendingPanes {
		pn := pp.pane
		proc := normalizePaneProcessName(pn.Process)
		isShell := mux.IsInteractiveShell(proc)
		locAXQL := ""
		if cand := axql.OpaqueLocationKey("", pn.RawLocationKey); cand != "" {
			if loc := snap.locationsByAXQL[cand]; loc != nil && loc.Live && loc.Kind == axql.LocationKindConcrete && loc.Host == "" {
				locAXQL = cand
			}
		}
		ident := &PaneIdentity{
			PickerKey:       pn.Key,
			AXQLKey:         pn.Key,
			Process:         proc,
			Shell:           isShell,
			Mux:             pn.Mux,
			RawLocationKey:  pn.RawLocationKey,
			LocationAXQLKey: locAXQL,
			RowIndex:        pn.RowIndex,
		}
		snap.panesByKey[pn.Key] = ident
		if locAXQL != "" {
			snap.locToPanes[locAXQL] = append(snap.locToPanes[locAXQL], pn.Key)
			if loc := snap.locationsByAXQL[locAXQL]; loc != nil && loc.ParentAXQLKey != "" {
				snap.locToPanes[loc.ParentAXQLKey] = append(snap.locToPanes[loc.ParentAXQLKey], pn.Key)
			}
		}

		row := axql.Row{
			axql.PaneFieldID:    pn.Key,
			axql.PaneFieldShell: isShell,
			axql.PaneFieldLive:  true,
		}
		setOptString(row, axql.PaneFieldProcess, proc)
		setOptString(row, axql.PaneFieldTitle, sanitizeSingleLine(pn.Title))
		setOptString(row, axql.PaneFieldDir, pn.Dir)
		if pn.HasDirExists {
			row[axql.PaneFieldDirExists] = pn.DirExists
		}
		setOptString(row, axql.PaneFieldMux, pn.Mux)
		setOptString(row, axql.PaneFieldLocation, sanitizeSingleLine(pn.LocationPath))
		setOptString(row, axql.PaneFieldLocationID, locAXQL)
		setOptTime(row, axql.PaneFieldUpdatedTimestamp, pn.UpdatedAt)

		paneRows = append(paneRows, row)
		paneRefs = append(paneRefs, ident)
	}

	// Step 4: Materialize Locations and LocationOccupancy rows with exact session counts.
	locCountByHost := map[string]int64{}
	for _, ak := range locOrder {
		e := locByAXQL[ak]
		ident := snap.locationsByAXQL[ak]
		sessCount := e.in.SessionCount
		if sessCount < 0 {
			if e.id.Live {
				sessCount = len(liveSessByLoc[ak])
			} else {
				seen := map[string]struct{}{}
				for _, aid := range e.in.Agents {
					if aid != "" && !adopt.IsNonAgentID(aid) {
						seen[aid] = struct{}{}
					}
				}
				sessCount = len(seen)
			}
		}
		locCountByHost[e.in.Host]++

		row := axql.Row{
			axql.LocationFieldID:           ak,
			axql.LocationFieldRemote:       e.id.Remote,
			axql.LocationFieldLive:         e.id.Live,
			axql.LocationFieldKind:         e.id.Kind,
			axql.LocationFieldOrigin:       e.in.Origin,
			axql.LocationFieldShellOnly:    e.in.ShellOnly,
			axql.LocationFieldSessionCount: int64(sessCount),
		}
		setOptString(row, axql.LocationFieldParentLocationID, e.parentAK)
		setOptString(row, axql.LocationFieldMux, e.muxName)
		setOptString(row, axql.LocationFieldInstance, axql.OpaqueLocationInstance(e.in.Host, e.in.Location.Instance))
		setOptString(row, axql.LocationFieldParentID, e.in.Location.SessionID)
		setOptString(row, axql.LocationFieldParent, e.in.Location.Session)
		setOptString(row, axql.LocationFieldWindowID, e.in.Location.WindowID)
		setOptString(row, axql.LocationFieldWindow, e.in.Location.Window)
		setOptString(row, axql.LocationFieldName, e.id.Name)
		setOptString(row, axql.LocationFieldPath, e.id.Path)
		setOptString(row, axql.LocationFieldHost, e.in.Host)
		if e.in.HasPaneCount || (e.id.Live && !e.id.Remote && e.id.Kind == axql.LocationKindConcrete) || e.in.PaneCount > 0 {
			row[axql.LocationFieldPaneCount] = int64(e.in.PaneCount)
		}
		if e.in.HasWindowIdx || e.in.WindowIndex > 0 || (e.id.Live && !e.id.Remote && e.in.Location.WindowID != "") {
			row[axql.LocationFieldWindowIndex] = int64(e.in.WindowIndex)
		}
		if len(e.in.Dirs) > 0 {
			setOptString(row, axql.LocationFieldDirs, strings.Join(e.in.Dirs, " "))
		}
		setOptTime(row, axql.LocationFieldUpdatedTimestamp, e.in.UpdatedAt)

		locRows = append(locRows, row)
		locRefs = append(locRefs, ident)

		occ := axql.Row{
			axql.LocationOccupancyFieldID:           ak,
			axql.LocationOccupancyFieldKind:         e.id.Kind,
			axql.LocationOccupancyFieldLive:         e.id.Live,
			axql.LocationOccupancyFieldSessionCount: int64(sessCount),
			axql.LocationOccupancyFieldShellOnly:    e.in.ShellOnly,
		}
		if pc, ok := row[axql.LocationFieldPaneCount]; ok {
			occ[axql.LocationOccupancyFieldPaneCount] = pc
		}
		setOptString(occ, axql.LocationOccupancyFieldHost, e.in.Host)
		setOptString(occ, axql.LocationOccupancyFieldMux, e.muxName)
		setOptString(occ, axql.LocationOccupancyFieldPath, e.id.Path)
		locOccRows = append(locOccRows, occ)
	}

	// Step 5: Materialize Hosts and HostSummary rows strictly within Scope.
	hostsIn := in.Hosts
	if len(hostsIn) == 0 && scope.allowsHost("") {
		hostsIn = []HostInput{{Name: "local", RawAlias: "", Key: "host:local", Status: "local", Configured: true}}
	}
	seenHostKey := map[string]bool{}
	for rowIdx, h := range hostsIn {
		rawAlias := h.RawAlias
		if rawAlias == "" && !strings.EqualFold(h.Name, "local") && h.Status != "local" {
			rawAlias = h.Name
		}
		if !scope.allowsHost(rawAlias) {
			continue
		}
		status := normalizeHostStatus(h.Status, rawAlias == "")
		name := h.Name
		if name == "" {
			name = cmp.Or(rawAlias, "local")
		}
		key := h.Key
		if key == "" {
			if rawAlias == "" {
				key = "host:local"
			} else {
				key = axql.OpaqueHostKey("alias", rawAlias)
			}
		}
		if seenHostKey[key] {
			continue
		}
		seenHostKey[key] = true

		ident := &HostIdentity{
			Name:       name,
			RawAlias:   rawAlias,
			AXQLKey:    key,
			Status:     status,
			Configured: h.Configured || status == "local",
			RowIndex:   rowIdx,
		}
		snap.hostsByAXQL[key] = ident
		hRow := axql.Row{
			axql.HostFieldID:         key,
			axql.HostFieldName:       name,
			axql.HostFieldStatus:     status,
			axql.HostFieldConfigured: ident.Configured,
		}
		setOptTime(hRow, axql.HostFieldFirstSeen, h.FirstSeen)
		setOptTime(hRow, axql.HostFieldLastSeen, h.LastSeen)
		hostRows = append(hostRows, hRow)
		hostRefs = append(hostRefs, ident)

		var sc, lsc, lc int64
		if status == "local" || (ident.Configured && (status == "online" || status == "unverified")) {
			sc = sessCountByHost[rawAlias]
			lsc = liveSessCountByHost[rawAlias]
			lc = locCountByHost[rawAlias]
		}
		hostSumRows = append(hostSumRows, axql.Row{
			axql.HostSummaryFieldID:               key,
			axql.HostSummaryFieldName:             name,
			axql.HostSummaryFieldStatus:           status,
			axql.HostSummaryFieldSessionCount:     sc,
			axql.HostSummaryFieldLiveSessionCount: lsc,
			axql.HostSummaryFieldLocationCount:    lc,
		})
	}

	frozen := axql.SnapshotInput{
		Now:               now,
		Sessions:          sessRows,
		Locations:         locRows,
		Hosts:             hostRows,
		SessionLocations:  sessLocRows,
		LocationOccupancy: locOccRows,
		HostSummary:       hostSumRows,
		Panes:             paneRows,
		SessionRefs:       sessRefs,
		LocationRefs:      locRefs,
		HostRefs:          hostRefs,
		PaneRefs:          paneRefs,
	}
	axqlSnap, err := axql.NewSnapshot(frozen)
	if err != nil {
		return nil, err
	}
	snap.frozen = frozen
	snap.axqlSnap = axqlSnap
	return snap, nil
}

// scopeSnapshotToLocations creates a lightweight in-memory *axql.Snapshot whose
// sessions and panes tables are filtered to entities matching locationKeys via
// many:many session_locations (plus extraSessionKeys), preserving exact LIMIT,
// OFFSET, JOIN, and GROUP BY semantics for named SELECT views.
func (s *LiveSnapshot) scopeSnapshotToLocations(locationKeys, extraSessionKeys []string) (*axql.Snapshot, error) {
	allowedSess := s.SessionsAtLocations(locationKeys, extraSessionKeys)
	allowedPanes := s.PanesAtLocations(locationKeys)
	allowedLocs := map[string]bool{}
	for _, lk := range s.resolveLocationAXQLKeys(locationKeys) {
		allowedLocs[lk] = true
	}

	derived := s.frozen
	derived.Sessions = nil
	derived.SessionRefs = nil
	derived.SessionLocations = nil
	derived.Panes = nil
	derived.PaneRefs = nil

	for i, ref := range s.frozen.SessionRefs {
		id, ok := ref.(*SessionIdentity)
		if ok && (allowedSess[id.PickerKey] || allowedSess[id.AXQLKey]) {
			derived.Sessions = append(derived.Sessions, s.frozen.Sessions[i])
			derived.SessionRefs = append(derived.SessionRefs, ref)
		}
	}
	for _, row := range s.frozen.SessionLocations {
		sk, _ := row[axql.SessionLocationFieldSessionID].(string)
		lk, _ := row[axql.SessionLocationFieldLocationID].(string)
		if allowedSess[sk] && allowedLocs[lk] {
			derived.SessionLocations = append(derived.SessionLocations, row)
		}
	}
	for i, ref := range s.frozen.PaneRefs {
		id, ok := ref.(*PaneIdentity)
		if ok && allowedPanes[id.PickerKey] {
			derived.Panes = append(derived.Panes, s.frozen.Panes[i])
			derived.PaneRefs = append(derived.PaneRefs, ref)
		}
	}

	return axql.NewSnapshot(derived)
}

func buildSessionAXQLRow(
	s *session.Session,
	rm view.RowMeta,
	db models.DB,
	ident *SessionIdentity,
	repRaw, prefRaw, obsLocAXQL string,
) axql.Row {
	archived := ident.Archived
	status := classifySessionStatus(archived, rm.State, rm.Activity, rm.Waiting)
	row := make(axql.Row, 40)

	row[axql.SessionFieldID] = ident.AXQLKey
	row[axql.SessionFieldStatus] = status

	setOptString(row, axql.SessionFieldHost, s.Host)
	setOptString(row, axql.SessionFieldName, s.Name)
	setOptString(row, axql.SessionFieldTitle, s.Title)
	setOptString(row, axql.SessionFieldDescription, cmp.Or(s.Name, s.Title))

	setOptString(row, axql.SessionFieldState, rm.State)
	setOptString(row, axql.SessionFieldLifecycle, rm.Lifecycle)
	setOptString(row, axql.SessionFieldActivity, rm.Activity)
	setOptString(row, axql.SessionFieldDisplayPhase, rm.DisplayPhase)
	setOptString(row, axql.SessionFieldWaiting, rm.Waiting)

	setOptString(row, axql.SessionFieldHarness, s.Harness)
	setOptString(row, axql.SessionFieldStore, s.Store)
	setOptString(row, axql.SessionFieldModel, s.Model)
	setOptString(row, axql.SessionFieldModelProvider, s.ModelProvider)
	setOptString(row, axql.SessionFieldEffort, s.Effort)
	setOptString(row, axql.SessionFieldDir, s.Dir)
	if s.Dir != "" {
		row[axql.SessionFieldDirExists] = !rm.DirGone
	}
	setOptString(row, axql.SessionFieldGroup, s.Group)
	setOptString(row, axql.SessionFieldParentID, axql.SessionReference(s.Host, s.Parent))
	row[axql.SessionFieldSubagent] = s.Subagent
	setOptString(row, axql.SessionFieldMode, s.Mode)
	setOptString(row, axql.SessionFieldProject, session.LabelValue(s.Labels, "project"))
	if len(s.Labels) > 0 {
		setOptString(row, axql.SessionFieldLabels, strings.Join(s.Labels, " "))
	}

	setOptString(row, axql.SessionFieldLocation, cmp.Or(rm.LocationPath, rm.Locator))
	if repRaw != "" {
		row[axql.SessionFieldLocationID] = axql.OpaqueLocationKey(s.Host, repRaw)
	} else if obsLocAXQL != "" {
		row[axql.SessionFieldLocationID] = obsLocAXQL
	}
	if prefRaw != "" {
		row[axql.SessionFieldPreferredLocationID] = axql.OpaqueLocationKey(s.Host, prefRaw)
	}
	setOptString(row, axql.SessionFieldMux, cmp.Or(rm.Mux, s.Mux))

	managed := s.Managed || rm.ManagedRunID != ""
	managedRunID := cmp.Or(rm.ManagedRunID, s.ManagedRunID)
	row[axql.SessionFieldLive] = ident.Live
	row[axql.SessionFieldArchived] = archived
	row[axql.SessionFieldManaged] = managed
	setOptString(row, axql.SessionFieldManagedRunID, managedRunID)
	row[axql.SessionFieldObservedOnly] = ident.ObservedOnly
	row[axql.SessionFieldNonAgent] = false
	row[axql.SessionFieldUnread] = rm.Unread
	row[axql.SessionFieldYolo] = rm.Yolo || s.Bypass
	row[axql.SessionFieldDone] = rm.Done
	row[axql.SessionFieldFailed] = rm.Failed
	row[axql.SessionFieldDetached] = rm.Detached

	setOptTime(row, axql.SessionFieldUpdatedTimestamp, view.ActivityTime(*s, rm))
	setOptTime(row, axql.SessionFieldCreatedTimestamp, s.Created)
	setOptTime(row, axql.SessionFieldLastOpenedTimestamp, s.LastOpened)
	if archived {
		setOptTime(row, axql.SessionFieldArchivedTimestamp, s.ArchivedAt)
	}

	if !s.UsageIncomplete || s.InTok > 0 {
		row[axql.SessionFieldInTokens] = int64(s.InTok)
	}
	if !s.UsageIncomplete || s.OutTok > 0 {
		row[axql.SessionFieldOutTokens] = int64(s.OutTok)
	}
	pct, win, hasCtx := view.ContextUsage(*s, db, rm)
	ctxWindow := cmp.Or(win, s.CtxWindow)
	if ctxWindow <= 0 && db != nil {
		if m, ok := db.Lookup(s.Model); ok && m.Context > 0 {
			ctxWindow = m.Context
		}
	}
	if s.CtxTok > 0 || hasCtx {
		row[axql.SessionFieldContextTokens] = int64(s.CtxTok)
	}
	if ctxWindow > 0 {
		row[axql.SessionFieldContextWindow] = int64(ctxWindow)
	}
	if hasCtx {
		row[axql.SessionFieldContextPct] = int64(pct)
	}

	return row
}

func paneInputFromSession(s *session.Session, rm view.RowMeta, pane mux.Pane, muxScope string, rowIdx int) PaneInput {
	proc := strings.TrimSpace(s.Process)
	if proc == "" && (pane.Cmd != "" || pane.Start != "") {
		// NormalizeProcessName extracts executable basename ONLY (never command body/args).
		proc = adopt.NormalizeProcessName(pane)
	}
	rawLoc := cmp.Or(rm.LocationKey, pane.Location.Key())
	locPath := cmp.Or(rm.LocationPath, pane.Location.DisplayPath(), rm.Locator)
	muxName := strings.ToLower(cmp.Or(rm.Mux, s.Mux, inferMuxName(muxScope, "", pane.Location.Instance)))
	updated := cmp.Or(s.Last, pane.OutputAt, pane.StatusAt)
	return PaneInput{
		Key:            session.Key(*s),
		Process:        proc,
		Title:          s.Title,
		Dir:            cmp.Or(s.Dir, pane.Cwd),
		DirExists:      s.Dir != "" && !rm.DirGone,
		HasDirExists:   s.Dir != "",
		Mux:            muxName,
		LocationPath:   locPath,
		RawLocationKey: rawLoc,
		UpdatedAt:      updated,
		RowIndex:       rowIdx,
	}
}

func classifySessionStatus(archived bool, st, act, waiting string) string {
	if archived {
		return "archived"
	}
	if st != state.Live {
		return "stopped"
	}
	if waiting != "" {
		return "waiting"
	}
	if act == state.Working {
		return "working"
	}
	return "idle"
}

func normalizeHostStatus(raw string, isLocal bool) string {
	if isLocal {
		return "local"
	}
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "local":
		return "local"
	case "online":
		return "online"
	case "disconnected", "offline":
		return "disconnected"
	case "never_seen", "pending", "":
		return "never_seen"
	case "unverified", "no ax", "old ax":
		return "unverified"
	default:
		return "unverified"
	}
}

func isKnownMuxBackend(name string) bool {
	switch name {
	case "tmux", "rex", "tern", "zellij", "herdr":
		return true
	default:
		return false
	}
}

func inferMuxName(muxScope, host, raw string) string {
	if host != "" {
		raw = strings.TrimPrefix(raw, "peer::")
		raw = strings.TrimPrefix(raw, host+"::")
	}
	if strings.HasPrefix(raw, "rex:") {
		return "rex"
	}
	if strings.HasPrefix(raw, "tern:") {
		return "tern"
	}
	backend, _, _ := strings.Cut(muxScope, ":")
	backend = strings.ToLower(strings.TrimSpace(backend))
	if owner, _, ok := mux.UnwrapValue(raw); ok && owner != "" {
		owner = strings.ToLower(owner)
		if host != "" {
			if isKnownMuxBackend(owner) {
				return owner
			}
			return ""
		}
		if backend == "composite" || (backend == "" && isKnownMuxBackend(owner)) {
			return owner
		}
	}
	if host != "" {
		return ""
	}
	if backend == "" || backend == "none" || backend == "composite" {
		return ""
	}
	return backend
}

// normalizePaneProcessName strips any command arguments, wrapper prefixes,
// paths, leading login-shell '-', or control chars so panes.process only ever
// exposes a single executable basename and never leaks command arguments.
func normalizePaneProcessName(raw string) string {
	fields := strings.Fields(sanitizeSingleLine(raw))
	for len(fields) > 0 && (fields[0] == "exec" || fields[0] == "env" || strings.Contains(fields[0], "=")) {
		fields = fields[1:]
	}
	if len(fields) == 0 {
		return "pane"
	}
	base := strings.TrimSpace(strings.TrimSuffix(strings.TrimPrefix(filepath.Base(fields[0]), "-"), ".exe"))
	if base == "" || base == "." || base == string(filepath.Separator) {
		return "pane"
	}
	return base
}

func sanitizeSingleLine(s string) string {
	return strings.TrimSpace(strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, s))
}

func setOptString(row axql.Row, field, val string) {
	if val != "" {
		row[field] = val
	}
}

func setOptTime(row axql.Row, field string, t time.Time) {
	if !t.IsZero() {
		row[field] = t.UTC()
	}
}
