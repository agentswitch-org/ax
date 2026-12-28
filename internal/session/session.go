package session

import (
	"bytes"
	"cmp"
	"encoding/json"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/agentswitch-org/ax/internal/axdir"
	"github.com/agentswitch-org/ax/internal/axlog"
	"github.com/agentswitch-org/ax/internal/broker"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/meta"
	"github.com/agentswitch-org/ax/internal/remap"
)

type Details struct {
	Harness         string    `json:"harness"`
	Store           string    `json:"store,omitempty"`
	ID              string    `json:"id"`
	Dir             string    `json:"dir"`
	Model           string    `json:"model"`
	ModelProvider   string    `json:"model_provider,omitempty"`
	Title           string    `json:"title"`
	Last            time.Time `json:"last"`
	InTok           int       `json:"in_tok"`
	OutTok          int       `json:"out_tok"`
	CacheReadT      int       `json:"cache_read_tok"`
	CacheWriteT     int       `json:"cache_write_tok"`
	CtxTok          int       `json:"ctx_tok"`
	CtxWindow       int       `json:"ctx_window"`
	Cost            float64   `json:"cost"`
	HasCost         bool      `json:"has_cost"`
	UsageIncomplete bool      `json:"usage_incomplete,omitempty"`
	Name            string    `json:"name,omitempty"`
	Group           string    `json:"group,omitempty"`
	Parent          string    `json:"parent,omitempty"`
	Subagent        bool      `json:"subagent,omitempty"`
	Mode            string    `json:"mode,omitempty"`
	Labels          []string  `json:"labels,omitempty"`
	Archived        bool      `json:"archived,omitempty"`
	ArchivedAt      time.Time `json:"archived_at,omitzero"`
}

// PeerTarget is a display hint corroborated by the same one-hop report.
type PeerTarget struct {
	Key, Path, Mux string
}

type Session struct {
	Details
	Host         string
	Format       string    `json:"-"`
	TranscriptAt time.Time `json:"-"`
	Database     string
	Isolated     bool
	File         string
	LivePane     string       `json:"-"`
	ObservedOnly bool         `json:"-"` // journal projection, never a route or a pane handle
	Managed      bool         `json:"-"` // local or reported by the owning peer
	ManagedRunID string       `json:"-"` // generation pin, including peer snapshots
	ManagedRun   *broker.Info `json:"-"` // immutable local observation, never persisted or used as action authority
	PeerTarget   *PeerTarget  `json:"-"`
	PeerLaunchID string       `json:"-"` // read-only evidence from this report, never a control route
	managedOnly  bool         // no indexed transcript yet
	ArchiveOwner string       `json:"-"` // scopes pane-only visibility, never a Session ID or routing credential
	NonAgent     bool         `json:"-"` // live non-agent process pane (never an AX agent Session)
	Process      string       `json:"-"` // normalized foreground process name for NonAgent panes
	Mux          string       `json:"-"` // backend multiplexer name for NonAgent panes
	LastOpened   time.Time
	Created      time.Time
	Effort       string
	TurnState    string    `json:",omitempty"` // last explicit harness turn signal, not process liveness
	TurnAt       time.Time `json:",omitzero"`
	Bypass       bool      `json:",omitempty"`
	BypassAt     time.Time `json:",omitzero"`  // last explicit Codex permission setting
	OMPMoved     bool      `json:",omitempty"` // native resume would fork this departed copy

	AmbiguousHistory bool `json:"-"` // distinct saved sources for the same native ID

	openCodeUpdated int64 // native time_updated, independent of display activity
}

func (s *Session) addTokens(u NormTokens) {
	s.InTok += u.In
	s.OutTok += u.Out
	s.CacheReadT += u.CacheRead
	s.CacheWriteT += u.CacheWrite
}

func (s *Session) setModel(model string) {
	if model == "" {
		return
	}
	if s.Model != "" && s.Model != model {
		s.CtxTok, s.CtxWindow = 0, 0
	}
	s.Model = model
}

func (s *Session) recordTurn(value string, at time.Time) {
	if !at.IsZero() && !at.Before(s.TurnAt) {
		s.TurnState, s.TurnAt = value, at
	}
}

func (s Session) IsNonAgent() bool {
	return s.NonAgent
}

func Key(s Session) string {
	if s.Host == "" {
		return s.ID
	}
	return s.Host + "/" + s.ID
}

const maxIndexedTitleRunes = 512

func clipIndexedTitle(s string) string {
	if len(s) <= maxIndexedTitleRunes {
		return s
	}
	count := 0
	cut := 0
	for i := range s {
		if count == maxIndexedTitleRunes-1 {
			cut = i
		}
		if count == maxIndexedTitleRunes {
			return strings.TrimRightFunc(s[:cut], unicode.IsSpace) + "…"
		}
		count++
	}
	return s
}

func titleText(txt string) string {
	t := strings.TrimSpace(txt)
	if t == "/clear" || t == "/new" || strings.HasPrefix(t, "# AGENTS.md instructions") && strings.Contains(t, "<INSTRUCTIONS>") {
		return ""
	}
	for _, skip := range []string{
		"<local-command-", "Caveat:", "<command-name>", "<command-message>",
		"<system-reminder>", "<task-notification>", "<environment_context>",
	} {
		if strings.HasPrefix(t, skip) {
			return ""
		}
	}
	return t
}

func Index(cfg config.Config) []Session {
	return VisibleRecords(index(cfg, broker.List), nil)
}

// IndexForDisplay includes unresolved supervisor generations. Keep them
// out of the index used by actions, exports and transcript resolution.
func IndexForDisplay(cfg config.Config) []Session {
	return VisibleRecords(index(cfg, broker.Census), nil)
}

// IndexForDisplayWith runs IndexForDisplay using the caller's broker snapshot
// provider so one observation shares a single supervisor census.
// The catalog applies VisibleRecords after the concurrent mux scan so
// revived pane owners take precedence over a saved deletion.
func IndexForDisplayWith(cfg config.Config, list func() []broker.Info) []Session {
	if list == nil {
		list = broker.Census
	}
	return index(cfg, list)
}

// IndexSaved is the transcript inventory for exports. A live process is not
// itself a backup source, even if it already has a native Session ID.
func IndexSaved(cfg config.Config) []Session {
	return VisibleRecords(index(cfg, nil), nil)
}

func index(cfg config.Config, list func() []broker.Info) []Session {
	readStart := time.Now()
	cache, dbCache, fileStamps, cacheGen := loadIndexCaches()
	type harnessResult struct {
		sessions   []Session
		seenPaths  []string
		changed    map[string]cacheEntry
		newStamps  map[string]transcriptStamp
		seenDBs    []string
		dbChanged  map[string]dbCacheEntry
		storeCount int
	}
	results := make([]harnessResult, len(cfg.Harnesses))
	runHarness := func(hi int, h config.Harness) {
		var res harnessResult
		if adapterName, ok := strings.CutPrefix(h.Format, "adapter:"); ok {
			seenID := map[string]int{}
			for _, s := range indexExternalHarness(cfg, adapterName, h) {
				if axdir.ValidateSessionID(s.ID) != nil {
					continue
				}
				if s.Last.IsZero() {
					s.Last = cmp.Or(s.TurnAt, s.TranscriptAt, s.Created)
				}
				if prev, found := seenID[s.ID]; found {
					if s.Last.After(res.sessions[prev].Last) {
						res.sessions[prev] = inStore(s, h, config.Store{})
					}
					continue
				}
				seenID[s.ID] = len(res.sessions)
				res.sessions = append(res.sessions, inStore(s, h, config.Store{}))
			}
			results[hi] = res
			return
		}
		needParents := h.Format == "pi" || h.Format == "omp"
		var parents map[string]string
		var seenID map[string]struct{ row, store int }
		remember := func(file *scannedTranscript) *Session {
			if !file.hasSess {
				return nil
			}
			res.seenPaths = append(res.seenPaths, file.path)
			if needParents {
				if parents == nil {
					parents = make(map[string]string, max(len(res.seenPaths), 16))
				}
				parents[filepath.Clean(file.path)] = file.sess.ID
			}
			if !file.cached {
				if res.changed == nil {
					res.changed = map[string]cacheEntry{}
				}
				cachedSess := file.sess
				cachedSess.Title = clipIndexedTitle(cachedSess.Title)
				miss := file.miss
				res.changed[file.path] = cacheEntry{
					UpdatesMTime: miss.updatesMTime, UpdatesSize: miss.updatesSize,
					UsageMTime: miss.usageMTime, UsageSize: miss.usageSize,
					MTime: file.mtime, Size: file.size,
					ByteOffset: miss.byteOffset, HeadHash: miss.headHash,
					HasActivity: miss.hasActivity, UnknownCost: miss.unknownCost,
					LastMsgID: miss.lastMsgID, LastMsgTok: miss.lastMsgTok,
					Format: h.Format, IDRe: h.IDRe, Sess: cachedSess, PiFamily: miss.piFamily,
				}
			} else if res.changed != nil {
				delete(res.changed, file.path)
			}
			if file.newStamp != nil {
				if res.newStamps == nil {
					res.newStamps = map[string]transcriptStamp{}
				}
				res.newStamps[file.path] = *file.newStamp
			}
			return &file.sess
		}
		re, err := regexp.Compile(h.IDRe)
		reOK := err == nil
		var idIdx int
		if reOK {
			idIdx = re.SubexpIndex("id")
		}
		stores := h.EffectiveStores()
		res.storeCount = len(stores)
		for priority, store := range stores {
			add := func(s Session) {
				if axdir.ValidateSessionID(s.ID) != nil {
					return
				}
				// Nested task files remain children even if the parent file
				// was removed or moved. Never offer a standalone resume.
				if h.Format == "omp" && strings.HasSuffix(filepath.ToSlash(store.Glob), "/sessions/*/*/*.jsonl") {
					s.Subagent = true
				}
				// Resolve missing clocks after merging any database summary, on
				// both fresh reads and cache hits, before deduplication and sorting.
				if s.Last.IsZero() {
					s.Last = cmp.Or(s.TurnAt, s.TranscriptAt, s.Created)
				}
				if seenID == nil {
					seenID = make(map[string]struct{ row, store int }, 16)
				}
				if prev, found := seenID[s.ID]; found {
					// Keep display priority, but don't treat it as authorization
					// to choose a conversation when resuming by ID.
					old := &res.sessions[prev.row]
					ambiguous := old.AmbiguousHistory || old.File != s.File || old.Database != s.Database
					if prev.store == priority && s.Last.After(old.Last) {
						*old = inStore(s, h, store)
					}
					old.AmbiguousHistory = ambiguous
					return
				}
				seenID[s.ID] = struct{ row, store int }{len(res.sessions), priority}
				res.sessions = append(res.sessions, inStore(s, h, store))
			}
			if store.DB != "" {
				var sessions []Session
				var entry dbCacheEntry
				var dbKey string
				var updated bool
				if h.Format == "antigravity" {
					dbKey = "agy:" + store.DB
					sessions, entry, updated = indexAntigravityCached(store.DB, dbCache[dbKey], func(path string) *Session {
						var scanned scannedTranscript
						scanTranscriptInto(h, path, false, cache, fileStamps, readStart, &scanned)
						return remember(&scanned)
					})
				} else {
					dbKey = "oc:" + store.DB
					sessions, entry, updated = indexOpencodeCached(store.DB, dbCache[dbKey])
				}
				if entry.DBMTime != 0 || entry.DBSize != 0 {
					res.seenDBs = append(res.seenDBs, dbKey)
					if updated {
						if res.dbChanged == nil {
							res.dbChanged = map[string]dbCacheEntry{}
						}
						res.dbChanged[dbKey] = entry
					}
				}
				if len(sessions) > 0 {
					res.sessions = slices.Grow(res.sessions, len(sessions))
					if seenID == nil {
						seenID = make(map[string]struct{ row, store int }, len(sessions))
					}
					for _, s := range sessions {
						add(s)
					}
				}
				continue
			}
			if !reOK {
				continue
			}
			files := scanTranscriptFiles(h, store, re, idIdx, cache, fileStamps, readStart)
			if len(files) > 0 {
				res.sessions = slices.Grow(res.sessions, len(files))
				res.seenPaths = slices.Grow(res.seenPaths, len(files))
				if seenID == nil {
					seenID = make(map[string]struct{ row, store int }, len(files))
				}
				if needParents && parents == nil {
					parents = make(map[string]string, len(files))
				}
				for i := range files {
					if s := remember(&files[i]); s != nil {
						add(*s)
					}
				}
			}
		}
		if h.Format == "pi" && parents != nil {
			markPiSubagents(res.sessions, parents)
		} else if h.Format == "omp" && parents != nil {
			for i := range res.sessions {
				s := &res.sessions[i]
				if id := parents[filepath.Dir(s.File)+".jsonl"]; id != "" && id != s.ID {
					s.Parent, s.Subagent = id, true
				}
			}
		} else if h.Format == "grok" {
			markGrokSubagents(res.sessions)
			grokContextWindows(res.sessions)
		}
		results[hi] = res
	}
	if len(cfg.Harnesses) == 1 {
		runHarness(0, cfg.Harnesses[0])
	} else if len(cfg.Harnesses) > 1 {
		var wg sync.WaitGroup
		for hi, h := range cfg.Harnesses {
			wg.Go(func() { runHarness(hi, h) })
		}
		wg.Wait()
	}

	totalSessions := 0
	nonEmptyCount := 0
	nonEmptyIdx := -1
	totalSeenPaths := 0
	totalSeenDBs := 0
	totalStores := 0
	anyChanged := false
	anyNewStamps := false
	for i := range results {
		res := &results[i]
		if len(res.sessions) > 0 {
			totalSessions += len(res.sessions)
			nonEmptyCount++
			nonEmptyIdx = i
		}
		totalSeenPaths += len(res.seenPaths)
		totalSeenDBs += len(res.seenDBs)
		totalStores += res.storeCount
		if len(res.changed) > 0 || len(res.dbChanged) > 0 {
			anyChanged = true
		}
		if len(res.newStamps) > 0 {
			anyNewStamps = true
		}
	}

	var out []Session
	switch {
	case totalSessions == 0:
		out = []Session{}
	case nonEmptyCount == 1:
		out = results[nonEmptyIdx].sessions
	default:
		out = make([]Session, 0, totalSessions)
		for i := range results {
			out = append(out, results[i].sessions...)
		}
	}

	needSave := anyChanged
	var seenPaths map[string]struct{}
	var seenDBs map[string]struct{}
	if !needSave {
		if totalStores <= 1 && totalSeenDBs == 0 && len(dbCache) == 0 && totalSeenPaths == len(cache) {
			// Single glob store with zero misses: every seen path is distinct and hit cache.
		} else {
			seenPaths = make(map[string]struct{}, len(cache))
			seenDBs = make(map[string]struct{}, len(dbCache))
			for i := range results {
				addSeen(seenPaths, results[i].seenPaths)
				addSeen(seenDBs, results[i].seenDBs)
			}
			needSave = len(seenPaths) != len(cache) || len(seenDBs) != len(dbCache)
		}
	}

	if needSave {
		if seenPaths == nil {
			seenPaths = make(map[string]struct{}, max(len(cache), totalSeenPaths))
			seenDBs = make(map[string]struct{}, max(len(dbCache), totalSeenDBs))
			for i := range results {
				addSeen(seenPaths, results[i].seenPaths)
				addSeen(seenDBs, results[i].seenDBs)
			}
		}
		var changed map[string]cacheEntry
		var dbChanged map[string]dbCacheEntry
		var newStamps map[string]transcriptStamp
		for i := range results {
			mergeChanged(&changed, results[i].changed, len(cache))
			mergeChanged(&dbChanged, results[i].dbChanged, len(dbCache))
			mergeChanged(&newStamps, results[i].newStamps, len(fileStamps))
		}
		nextStamps := mergeIndexCache(fileStamps, newStamps, seenPaths)
		saveIndexCache(mergeIndexCache(cache, changed, seenPaths), mergeIndexCache(dbCache, dbChanged, seenDBs), nextStamps)
	} else if anyNewStamps {
		nextStamps := make(map[string]transcriptStamp, len(cache))
		for k, v := range fileStamps {
			nextStamps[k] = v
		}
		for i := range results {
			for k, v := range results[i].newStamps {
				nextStamps[k] = v
			}
		}
		updateLoadedFileStamps(cacheGen, nextStamps)
	}

	if list != nil {
		out = mergeManaged(out, list())
	}
	ApplyMetadata(out)

	rm, err := remap.Load()
	if err != nil {
		axlog.Printf("load directory map: %v", err)
	}
	opened := meta.LoadAllOpened()
	if len(rm) > 0 || len(opened) > 0 {
		for i := range out {
			if nd, ok := rm[out[i].Dir]; ok && !out[i].managedOnly {
				out[i].Dir = nd
			}
			out[i].LastOpened = opened.At(Key(out[i]))
		}
	}
	slices.SortFunc(out, func(a, b Session) int {
		return cmp.Or(b.Last.Compare(a.Last), cmp.Compare(a.ID, b.ID))
	})
	return out
}

func addSeen(dst map[string]struct{}, keys []string) {
	for _, k := range keys {
		dst[k] = struct{}{}
	}
}

func mergeChanged[V any](dst *map[string]V, src map[string]V, baseCap int) {
	if len(src) == 0 {
		return
	}
	if *dst == nil {
		*dst = make(map[string]V, baseCap+len(src))
	}
	for k, v := range src {
		(*dst)[k] = v
	}
}

func mergeIndexCache[V any](old, changed map[string]V, seen map[string]struct{}) map[string]V {
	fresh := changed
	if fresh == nil {
		fresh = make(map[string]V, len(seen))
	}
	for k := range seen {
		if _, updated := fresh[k]; !updated {
			fresh[k] = old[k]
		}
	}
	return fresh
}

// RefreshManaged updates a reused picker snapshot without rescanning transcript
// stores. A peer-only update must instead retain the same local observation.
func RefreshManaged(rows []Session) []Session {
	return RefreshManagedWith(rows, broker.Census)
}

// RefreshManagedWith updates a reused picker snapshot using the caller's broker
// snapshot provider so one observation shares a single supervisor census.
func RefreshManagedWith(rows []Session, list func() []broker.Info) []Session {
	if list == nil {
		list = broker.Census
	}
	rows = slices.DeleteFunc(rows, func(s Session) bool { return s.managedOnly })
	for i := range rows {
		if rows[i].Host == "" && rows[i].Managed {
			rows[i].Managed, rows[i].ManagedRunID, rows[i].ManagedRun = false, "", nil
		}
	}
	rows = mergeManaged(rows, list())
	n := len(rows)
	for n > 0 && rows[n-1].managedOnly {
		n--
	}
	if n < len(rows) {
		ApplyMetadata(rows[n:])
		for i := n; i < len(rows); i++ {
			rows[i].LastOpened = meta.OpenedAt(rows[i].ID)
		}
	}
	return rows
}

// Join only the active identity, never the original launch key. Keep the
// supervisor observation out of the file/database caches and activity clocks.
func mergeManaged(rows []Session, runs []broker.Info) []Session {
	if len(runs) == 0 {
		return rows
	}
	active := make(map[string]*broker.Info, len(runs))
	for i := range runs {
		run := &runs[i]
		if run.ID == "" {
			continue
		}
		if _, duplicate := active[run.ID]; duplicate {
			active[run.ID] = nil // ambiguous owner
		} else {
			active[run.ID] = run
		}
	}
	// Multiple configured aliases can index the same native ID. Only the
	// launching harness's transcript belongs on that live row.
	joined := make(map[string]bool, len(active))
	n := 0
	for i := range rows {
		s := &rows[i]
		if run := active[s.ID]; run != nil && s.Host == "" && !s.NonAgent && s.LivePane == "" {
			if joined[s.ID] || s.Harness != run.Harness || s.Subagent {
				continue
			}
			s.Managed, s.ManagedRunID, s.ManagedRun = true, run.RunID, run
			joined[s.ID] = true
		}
		if n != i {
			rows[n] = *s
		}
		n++
	}
	clear(rows[n:])
	rows = rows[:n]
	for i := range runs {
		run := &runs[i]
		id := run.ID
		if id == "" {
			// Never associate a gap with the launch ID or the last transcript.
			id = "proc-run-" + run.RunID
		} else if active[id] != run || joined[id] {
			continue
		}
		rows = append(rows, Session{
			Details: Details{ID: id, Harness: run.Harness, Dir: run.Dir},
			Format:  run.Format, Created: run.Started, ObservedOnly: run.ID == "",
			Managed: true, ManagedRunID: run.RunID, ManagedRun: run, managedOnly: true,
		})
	}
	return rows
}

func markPiSubagents(sessions []Session, parents map[string]string) {
	for i := range sessions {
		s := &sessions[i]
		run := filepath.Dir(s.File)
		index, err := strconv.Atoi(strings.TrimPrefix(filepath.Base(run), "run-"))
		if filepath.Base(s.File) != "session.jsonl" || !strings.HasPrefix(filepath.Base(run), "run-") || err != nil || index < 0 {
			continue
		}
		parent := filepath.Dir(filepath.Dir(run)) + ".jsonl"
		if id := parents[parent]; id != "" && id != s.ID {
			s.Parent, s.Subagent = id, true
		}
	}
}

func ApplyMetadata(sessions []Session) {
	// Discovery already merged pane and routed metadata from one snapshot.
	ids := make([]string, len(sessions))
	n := 0
	for i := range sessions {
		if sessions[i].Host == "" && sessions[i].LivePane == "" && sessions[i].ID != "" {
			ids[i] = sessions[i].ID
			n++
		}
	}
	if n == 0 {
		return
	}
	meta.VisitForIDs(ids, func(i int, m meta.Meta) {
		sessions[i].ApplyMeta(m)
	})
}

func (s *Session) ApplyMeta(m meta.Meta) {
	s.Name, s.Group, s.Mode = cmp.Or(m.Name, s.Name), m.Group, m.Mode
	s.Effort, s.Labels = cmp.Or(m.Effort, s.Effort), slices.Clone(m.Labels)
	if m.ArchiveOwner == "" || m.ArchiveOwner == s.ArchiveOwner {
		s.Archived, s.ArchivedAt = m.Archived, m.ArchivedAt
	}
}

func inStore(s Session, h config.Harness, store config.Store) Session {
	s.Harness, s.Store, s.Format = h.Name, store.Label, h.Format
	s.Title = clipIndexedTitle(s.Title)
	if s.CtxWindow == 0 && s.Model != "" {
		s.CtxWindow = max(0, h.ContextWindows[s.Model])
	}
	s.Dir = config.TranslateCwd(store, s.Dir)
	return s
}

func (s *Session) recordTime(timestamp string) time.Time {
	t := parseTime(timestamp)
	if !t.IsZero() {
		if t.After(s.Last) {
			s.Last = t
		}
		if s.Created.IsZero() || t.Before(s.Created) {
			s.Created = t
		}
	}
	return t
}

func parseTime(s string) time.Time {
	t, _ := time.Parse(time.RFC3339, s)
	return t
}

func extractText(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var str string
	if json.Unmarshal(raw, &str) == nil {
		return strings.TrimSpace(str)
	}
	var blocks []struct {
		Text string `json:"text"`
	}
	if json.Unmarshal(raw, &blocks) == nil {
		var text strings.Builder
		for _, b := range blocks {
			if part := strings.TrimSpace(b.Text); part != "" {
				if text.Len() > 0 {
					text.WriteByte('\n')
				}
				text.WriteString(part)
			}
		}
		return text.String()
	}
	return ""
}

type conversionRecord struct {
	Imported struct {
		UsageUnknown bool `json:"usageUnknown"`
	} `json:"axConversion"`
}

type messageRecord struct {
	conversionRecord
	Type          string          `json:"type"`
	ID            string          `json:"id"`
	SessionID     string          `json:"sessionId"`
	AgentID       string          `json:"agentId"`
	Sidechain     bool            `json:"isSidechain"`
	IsMeta        bool            `json:"isMeta"`
	Cwd           string          `json:"cwd"`
	Name          string          `json:"name"`
	AiTitle       string          `json:"aiTitle"`
	Timestamp     string          `json:"timestamp"`
	ModelID       string          `json:"modelId"`
	Model         string          `json:"model"`
	Title         string          `json:"title"`
	ThinkingLevel string          `json:"thinkingLevel"`
	CustomType    string          `json:"customType"`
	Details       json.RawMessage `json:"details"`
	APIError      bool            `json:"isApiErrorMessage"`
	Error         json.RawMessage `json:"error"`
	Message       messageBody     `json:"message"`
}

type messageBody struct {
	ID           string          `json:"id"`
	Role         string          `json:"role"`
	Model        string          `json:"model"`
	ClaudeStop   string          `json:"stop_reason"`
	PiStop       string          `json:"stopReason"`
	ErrorMessage json.RawMessage `json:"errorMessage"`
	ErrorStatus  json.RawMessage `json:"errorStatus"`
	ToolCallID   string          `json:"toolCallId"`
	IsError      bool            `json:"isError"`
	Provider     string          `json:"provider"`
	Content      json.RawMessage `json:"content"`
	Usage        struct {
		Input        int `json:"input_tokens"`
		Output       int `json:"output_tokens"`
		CacheRead    int `json:"cache_read_input_tokens"`
		CacheWrite   int `json:"cache_creation_input_tokens"`
		PiInput      int `json:"input"`
		PiOutput     int `json:"output"`
		PiCacheRead  int `json:"cacheRead"`
		PiCacheWrite int `json:"cacheWrite"`
		Cost         struct {
			Total *float64 `json:"total"`
		} `json:"cost"`
	} `json:"usage"`
}

func (m messageBody) tokens(claude bool) NormTokens {
	u := m.Usage
	if claude {
		return NormTokens{In: u.Input, Out: u.Output, CacheRead: u.CacheRead, CacheWrite: u.CacheWrite}
	}
	return NormTokens{In: u.PiInput, Out: u.PiOutput, CacheRead: u.PiCacheRead, CacheWrite: u.PiCacheWrite}
}

func (r messageRecord) role(claude bool) string {
	if claude {
		if r.Type == "user" || r.Type == "assistant" {
			return r.Type
		}
	} else if r.Type == "message" {
		return r.Message.Role
	}
	return ""
}

type parseResult struct {
	sess        *Session
	byteOffset  int64
	headHash    uint64
	hasActivity bool
	unknownCost bool
	lastMsgID   string
	lastMsgTok  NormTokens
}

func parseMessages(path string, claude bool) *Session {
	return parseMessagesWithState(path, claude, false, nil).sess
}

func parseMessagesWithState(path string, claude, omp bool, prev *cacheEntry) parseResult {
	unknownCost := false
	var seen map[string]NormTokens
	var questions map[string]bool
	var activity time.Time
	var lastMsgID string
	var lastMsgTok NormTokens
	s, endOffset, headHash := parseRecordsWithState(path, prev, prev != nil && prev.Sess.TurnState != "blocked", func(base *Session) {
		unknownCost = prev.UnknownCost
		if prev.HasActivity {
			activity = base.Last
		}
		if claude && prev.LastMsgID != "" {
			seen = map[string]NormTokens{prev.LastMsgID: prev.LastMsgTok}
			lastMsgID, lastMsgTok = prev.LastMsgID, prev.LastMsgTok
		}
	}, func(s *Session, r *messageRecord) {
		s.UsageIncomplete = s.UsageIncomplete || r.Imported.UsageUnknown
		stamp := s.recordTime(r.Timestamp)
		if claude || r.Type == "session" {
			id := r.SessionID
			if !claude {
				id = r.ID
			}
			if id != "" && !s.Subagent {
				s.ID = id
			}
			s.Dir = cmp.Or(s.Dir, r.Cwd)
		}
		if claude && r.Sidechain {
			s.Subagent, s.Parent = true, cmp.Or(s.Parent, r.SessionID)
			s.ID = cmp.Or(r.AgentID, s.ID)
		}
		if omp {
			switch r.Type {
			case "title", "session":
				if title := strings.Join(strings.Fields(r.Title), " "); title != "" {
					s.Title = title
				}
			case "thinking_level_change":
				s.Effort = r.ThinkingLevel
			case "custom_message":
				if r.CustomType == "session-transfer" {
					var transfer struct{ Kind string }
					if json.Unmarshal(r.Details, &transfer) == nil {
						switch transfer.Kind {
						case "departed":
							s.OMPMoved = true
						case "arrived", "forked":
							s.OMPMoved = false
						}
					}
				}
			case "model_change":
				provider, model, ok := strings.Cut(r.Model, "/")
				if !ok {
					provider, model = "", r.Model
				}
				s.ModelProvider = provider
				s.setModel(model)
			case "message":
				if r.Message.Role == "assistant" && r.Message.Provider != "" {
					s.ModelProvider = r.Message.Provider
				}
			}
		}
		if !claude && r.Type == "session_info" {
			s.Name = strings.TrimSpace(strings.Join(strings.FieldsFunc(r.Name, unicode.IsControl), " "))
		}
		if claude && r.AiTitle != "" {
			s.Title = r.AiTitle
		}
		if !claude && r.Type == "model_change" {
			s.setModel(r.ModelID)
		}
		if !claude && r.Type == "compaction" {
			s.CtxTok = 0
		} // tokensBefore is not current usage
		m, role := r.Message, r.role(claude)
		text := ""
		if role == "user" {
			text = extractText(m.Content)
		}
		if claude && (role == "user" || role == "assistant") && (len(questions) > 0 || bytes.Contains(m.Content, []byte(`"AskUserQuestion"`))) {
			var blocks []struct {
				Type, Name, ID string
				ToolUseID      string `json:"tool_use_id"`
			}
			_ = json.Unmarshal(m.Content, &blocks)
			if role == "user" && titleText(text) != "" {
				clear(questions)
			}
			for _, b := range blocks {
				switch {
				case role == "assistant" && b.Type == "tool_use" && b.Name == "AskUserQuestion" && b.ID != "":
					if questions == nil {
						questions = map[string]bool{}
					}
					questions[b.ID] = true
					s.recordTurn("blocked", stamp)
				case role == "user" && b.Type == "tool_result":
					delete(questions, b.ToolUseID)
				}
			}
		}
		switch {
		case role == "assistant" && (r.failed(claude) || claude && (m.ClaudeStop == "end_turn" || m.ClaudeStop == "max_tokens" || m.ClaudeStop == "stop_sequence" || m.ClaudeStop == "refusal")):
			clear(questions)
			s.recordTurn("stop", stamp)
		case len(questions) > 0:
		case role == "user" && (text == "" || titleText(text) != "") || role == "toolResult":
			s.recordTurn("working", stamp)
		case role == "assistant" && !claude && (m.PiStop == "stop" || m.PiStop == "aborted"):
			s.recordTurn("stop", stamp)
		case role == "assistant" && (claude && m.ClaudeStop == "tool_use" || !claude && m.PiStop == "toolUse"):
			s.recordTurn("working", stamp)
		}
		if role != "" && role != "system" && (role != "user" || text == "" || titleText(text) != "") && stamp.After(activity) {
			activity = stamp
		}
		if role == "user" && s.Title == "" {
			s.Title = titleText(text)
		}
		if claude && role != "assistant" || !claude && r.Type != "message" {
			return
		}
		if m.Model != "" && m.Model != "unknown" && m.Model != "ax-import" && (!claude || !strings.HasPrefix(m.Model, "<")) {
			s.setModel(m.Model)
		}
		u := m.tokens(claude)
		ctx := u.In + u.CacheRead + u.CacheWrite
		if !claude {
			ctx += u.Out
		} // Pi's context estimate includes the assistant response
		if ctx > 0 {
			s.CtxTok = ctx
		}
		if claude && m.ID != "" {
			prevTok := seen[m.ID]
			next := NormTokens{
				In: max(prevTok.In, u.In), Out: max(prevTok.Out, u.Out),
				CacheRead: max(prevTok.CacheRead, u.CacheRead), CacheWrite: max(prevTok.CacheWrite, u.CacheWrite),
			}
			s.addTokens(NormTokens{
				In: next.In - prevTok.In, Out: next.Out - prevTok.Out,
				CacheRead: next.CacheRead - prevTok.CacheRead, CacheWrite: next.CacheWrite - prevTok.CacheWrite,
			})
			if seen == nil {
				seen = map[string]NormTokens{}
			}
			seen[m.ID] = next
			lastMsgID, lastMsgTok = m.ID, next
		} else {
			s.addTokens(u)
		}
		if !claude && role == "assistant" {
			if r.Imported.UsageUnknown || m.Usage.Cost.Total == nil {
				unknownCost = true
			} else {
				s.Cost += *m.Usage.Cost.Total
				s.HasCost = true
			}
		}
	})
	if s != nil {
		if !activity.IsZero() {
			s.Last = activity
		}
		if s.Dir == "" && !omp {
			s.Dir = dirFromMangled(path)
		}
		s.HasCost = s.HasCost && !unknownCost
	}
	return parseResult{
		sess: s, byteOffset: endOffset, headHash: headHash,
		hasActivity: !activity.IsZero(), unknownCost: unknownCost,
		lastMsgID: lastMsgID, lastMsgTok: lastMsgTok,
	}
}

type codexPermissionsRecord struct {
	Approval string                `json:"approval_policy"`
	Active   struct{ ID string }   `json:"active_permission_profile"`
	Sandbox  struct{ Type string } `json:"sandbox_policy"`
}

func (p codexPermissionsRecord) apply(s *Session, at time.Time) {
	if p.Approval == "" || at.IsZero() || at.Before(s.BypassAt) {
		return
	}
	if p.Active.ID == "" && p.Sandbox.Type == "" {
		return
	}
	full := p.Active.ID == ":danger-full-access"
	if p.Sandbox.Type != "" {
		full = p.Sandbox.Type == "danger-full-access"
	}
	s.Bypass, s.BypassAt = full && p.Approval == "never", at
}

type codexRec struct {
	conversionRecord
	Type      string `json:"type"`
	Timestamp string `json:"timestamp"`
	Payload   struct {
		ID, Cwd, Model, Type, Role, Name string
		ModelProvider                    string `json:"model_provider"`
		ThreadID                         string `json:"thread_id"`
		codexPermissionsRecord
		Settings struct {
			Model    string
			Provider string `json:"model_provider_id"`
			codexPermissionsRecord
		} `json:"thread_settings"`
		CallID         string          `json:"call_id"`
		ParentThreadID string          `json:"parent_thread_id"`
		ThreadSource   string          `json:"thread_source"`
		Source         json.RawMessage `json:"source"`
		Content        json.RawMessage `json:"content"`
		CtxWindow      int             `json:"model_context_window"`
		Info           *struct {
			Total  *codexTokUsage `json:"total_token_usage"`
			Last   *codexTokUsage `json:"last_token_usage"`
			Window int            `json:"model_context_window"`
		} `json:"info"`
	} `json:"payload"`
}

type codexTokUsage struct {
	Total  int `json:"total_tokens"`
	Input  int `json:"input_tokens"`
	Cached int `json:"cached_input_tokens"`
	Output int `json:"output_tokens"`
}

func parseCodex(path string) *Session {
	return parseCodexWithState(path, nil).sess
}

func parseCodexWithState(path string, prev *cacheEntry) parseResult {
	var activity time.Time
	var inputCalls map[string]bool
	s, endOffset, headHash := parseRecordsWithState(path, prev, prev != nil && prev.Sess.TurnState != "blocked", func(base *Session) {
		if prev.HasActivity {
			activity = base.Last
		}
	}, func(s *Session, r *codexRec) {
		s.UsageIncomplete = s.UsageIncomplete || r.Imported.UsageUnknown
		stamp := s.recordTime(r.Timestamp)
		p := r.Payload
		switch r.Type {
		case "session_meta", "turn_context":
			if r.Type == "session_meta" && p.ID != "" {
				s.ID = p.ID
				s.ModelProvider = p.ModelProvider
				var source struct {
					Subagent json.RawMessage `json:"subagent"`
				}
				var agent struct {
					ThreadSpawn struct {
						Parent string `json:"parent_thread_id"`
					} `json:"thread_spawn"`
				}
				if json.Unmarshal(p.Source, &source) == nil {
					json.Unmarshal(source.Subagent, &agent)
				}
				s.Parent = cmp.Or(p.ParentThreadID, agent.ThreadSpawn.Parent)
				s.Subagent = s.Parent != "" || p.ThreadSource == "subagent" || len(source.Subagent) > 0 && string(source.Subagent) != "null"
			}
			if r.Type == "turn_context" {
				p.codexPermissionsRecord.apply(s, stamp)
				s.setModel(p.Model)
			}
			s.Dir = cmp.Or(s.Dir, p.Cwd)
		case "event_msg":
			if p.ThreadID != "" && s.ID != "" && p.ThreadID != s.ID {
				return
			}
			switch p.Type {
			case "thread_settings_applied":
				if p.Settings.Provider != "" {
					s.ModelProvider = p.Settings.Provider
				}
				p.Settings.codexPermissionsRecord.apply(s, stamp)
				// /model can change settings before another turn_context exists.
				s.setModel(p.Settings.Model)
			case "task_started":
				clear(inputCalls)
				s.recordTurn("working", stamp)
				if p.CtxWindow > 0 {
					s.CtxWindow = p.CtxWindow
				}
			case "error", "turn_failed", "task_failed", "task_complete", "turn_aborted":
				if codexFailed(p.Type) && stamp.After(activity) {
					activity = stamp
				}
				clear(inputCalls)
				s.recordTurn("stop", stamp)
			}
			if p.Type == "token_count" && p.Info != nil {
				if p.Info.Window > 0 {
					s.CtxWindow = p.Info.Window
				}
				if total := p.Info.Total; total != nil {
					s.InTok = max(0, total.Input-total.Cached)
					s.CacheReadT = total.Cached
					s.OutTok = total.Output
				}
				if p.Info.Last != nil {
					s.CtxTok = cmp.Or(p.Info.Last.Total, p.Info.Last.Input)
				}
			}
		case "response_item":
			switch {
			case p.Type == "function_call" && p.Name == "request_user_input" && p.CallID != "":
				if inputCalls == nil {
					inputCalls = map[string]bool{}
				}
				inputCalls[p.CallID] = true
				s.recordTurn("blocked", stamp)
			case p.Type == "function_call_output" && inputCalls[p.CallID]:
				delete(inputCalls, p.CallID)
				if len(inputCalls) == 0 {
					s.recordTurn("working", stamp)
				}
			}
			txt := ""
			if p.Type == "message" && p.Role == "user" {
				txt = titleText(extractText(p.Content))
			}
			conversation := p.Type == "message" && (p.Role == "assistant" || p.Role == "user" && txt != "")
			switch p.Type {
			case "function_call", "function_call_output", "custom_tool_call", "custom_tool_call_output", "reasoning":
				conversation = true
			}
			if conversation && stamp.After(activity) {
				activity = stamp
			}
			if s.Title != "" {
				return
			}
			if p.Type == "message" && p.Role == "user" {
				if txt != "" && !strings.HasPrefix(txt, "<") {
					s.Title = txt
				}
			}
		}
	})
	if s != nil && !activity.IsZero() {
		s.Last = activity
	}
	return parseResult{sess: s, byteOffset: endOffset, headHash: headHash, hasActivity: !activity.IsZero()}
}

func parseByFormatWithState(format, path string, prev *cacheEntry) parseResult {
	switch format {
	case "claude", "pi", "omp":
		return parseMessagesWithState(path, format == "claude", format == "omp", prev)
	case "codex":
		return parseCodexWithState(path, prev)
	case "grok":
		return parseResult{sess: parseGrok(path)}
	case "antigravity":
		return parseAntigravityWithState(path, prev)
	}
	return parseResult{}
}

func ParseByFormat(format, path string) *Session {
	return parseByFormatWithState(format, path, nil).sess
}

type Turn struct {
	Role   string
	Text   string
	Time   time.Time
	Model  string      `json:"model,omitempty"`
	Tokens *NormTokens `json:"tokens,omitempty"`
	Trace  []TraceItem `json:"trace,omitempty"`
}

func RecentTextForSession(format, id, path string, n int, includeTools ...bool) []Turn {
	return RecentTextForSessionWithConfig(config.Config{}, format, id, path, n, includeTools...)
}

func RecentTextForSessionWithConfig(cfg config.Config, format, id, path string, n int, includeTools ...bool) []Turn {
	if n <= 0 {
		return nil
	}
	if adapterName, ok := strings.CutPrefix(format, "adapter:"); ok {
		tools := len(includeTools) > 0 && includeTools[0]
		if turns, handled := readExternalTurns(cfg, adapterName, id, path, n, tools); handled {
			for i := range turns {
				if turns[i].Role == "error" {
					turns[i].Text = failureText(turns[i].Text)
				}
			}
			return turns
		}
	}
	return RecentText(format, path, n, includeTools...)
}

func RecentText(format, path string, n int, includeTools ...bool) []Turn {
	if n <= 0 {
		return nil
	}
	if format == "grok" {
		return recentTextTurns(n, func(emit func(NormTurn)) { walkNormTurns(format, path, 0, true, emit, includeTools...) })
	}
	turns, _, _ := RecentJSONLText(format, path, n, includeTools...)
	return turns
}

func recentTextTurns(n int, walk func(func(NormTurn))) []Turn {
	var turns []Turn
	next := 0
	walk(func(record NormTurn) {
		t := Turn{Role: record.Role, Text: record.Text, Time: parseTime(record.Ts)}
		if record.Role == "error" {
			t.Model, t.Tokens = record.Model, tokensPtr(record.Tokens)
		}
		if len(turns) < n {
			turns = append(turns, t)
			return
		}
		turns[next] = t
		next = (next + 1) % n
	})
	if next == 0 {
		return turns
	}
	ordered := append(make([]Turn, 0, len(turns)), turns[next:]...)
	return append(ordered, turns[:next]...)
}

func FullText(format, path string) string {
	var b strings.Builder
	walkTurns(format, path, func(t Turn) {
		b.WriteString(t.Text)
		b.WriteByte('\n')
	})
	return b.String()
}

func walkTurns(format, path string, emit func(Turn)) {
	walkNormTurns(format, path, 0, true, func(t NormTurn) {
		emit(Turn{Role: t.Role, Text: t.Text, Time: parseTime(t.Ts)})
	})
}

func dirFromMangled(path string) string {
	name := filepath.Base(filepath.Dir(path))
	if !strings.HasPrefix(name, "-") {
		return ""
	}
	return strings.ReplaceAll(name, "-", "/")
}
