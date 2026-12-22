package view

import (
	"cmp"
	"fmt"
	"os"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/agentswitch-org/ax/internal/build"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/models"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/state"
	"github.com/agentswitch-org/ax/internal/textcache"
	terminal "github.com/charmbracelet/x/ansi"
)

type RowMeta struct {
	state.Runtime
	SeenAt        time.Time // observation only, never evidence of conversation activity
	ScreenContext string    // displayed by a verified Pi pane, e.g. 37.5%/272k
	Locator       string
	LocationKey   string
	LocationPath  string
	Mux           string
	DirGone       bool
	Lifecycle     string
	DisplayPhase  string
	Archived      bool
	Detached      bool
	Unread        bool
	History       bool
	NonAgent      bool
}

var spinner = []string{"⠋", "⠙", "⠹", "⠸", "⠼", "⠴", "⠦", "⠧", "⠇", "⠏"}

var harnessHues = map[string]string{
	"claude":      "38;5;215",
	"pi":          "38;5;140",
	"omp":         "38;5;147",
	"codex":       "38;5;114",
	"opencode":    "38;5;75",
	"grok":        "38;5;210",
	"agy":         "38;5;80",
	"antigravity": "38;5;80",
}

var hueCycle = []string{"38;5;215", "38;5;140", "38;5;114", "38;5;75", "38;5;210", "38;5;80"}

func harnessBadge(s session.Session) string {
	if s.NonAgent {
		return ANSI("2", cmp.Or(s.Process, "pane"))
	}
	name := ANSI(hueFor(s.Harness), s.Harness)
	if s.Store == "" {
		return name
	}
	return name + ANSI("2", "·"+s.Store)
}

func harnessBadgePlain(s session.Session) string {
	if s.NonAgent {
		return cmp.Or(s.Process, "pane")
	}
	if s.Store == "" {
		return s.Harness
	}
	return s.Harness + "·" + s.Store
}

func hueFor(name string) string {
	if h, ok := harnessHues[name]; ok {
		return h
	}
	var sum uint64
	for _, r := range name {
		sum = sum*31 + uint64(r)
	}
	return hueCycle[sum%uint64(len(hueCycle))]
}

// LastEvent excludes file metadata, process birth and AX visits.
func LastEvent(s session.Session, m RowMeta) time.Time {
	at := s.Last
	for _, t := range []time.Time{s.TurnAt, m.SignalAt, m.StoppedAt, m.TerminalAt} {
		if t.After(at) {
			at = t
		}
	}
	return at
}

func ActivityTime(s session.Session, m RowMeta) time.Time {
	return cmp.Or(LastEvent(s, m), s.TranscriptAt, s.Created)
}

// With read-only AX state (or before metadata arrives), retain the first
// observation for this process. Never turn a redraw into fresh activity.
var (
	transientObsMu  sync.Mutex
	transientObs    = map[string]time.Time{}
	maxTransientObs = 4096
)

func observeTransient(key string) time.Time {
	transientObsMu.Lock()
	defer transientObsMu.Unlock()
	if t, ok := transientObs[key]; ok {
		return t
	}
	if len(transientObs) >= maxTransientObs {
		clear(transientObs)
	}
	now := time.Now()
	transientObs[key] = now
	return now
}

func UpdatedAge(s session.Session, m RowMeta) string {
	if at := ActivityTime(s, m); !at.IsZero() {
		return Age(at)
	}
	seen := cmp.Or(m.SeenAt, s.LastOpened)
	if seen.IsZero() {
		seen = observeTransient(session.Key(s))
	}
	return "seen " + Age(seen)
}

func ageColor(t time.Time, s string) string {
	switch d := time.Since(t); {
	case d < time.Hour:
		return ANSI("32", s)
	case d < 24*time.Hour:
		return s
	case d < 7*24*time.Hour:
		return ANSI("2", s)
	default:
		return ANSI("38;5;242", s)
	}
}

type column struct {
	key   string
	label string
	width int
	desc  bool
	help  string
}

// Request monochrome glyphs only (never color emojis).
const (
	yoloSkull     = "☠︎"     // U+2620, VS15 (portable monochrome text presentation)
	yoloSkullNerd = "\uEF0E" // Nerd Font v3 fa-skull_crossbones (full-height monochrome, 1-cell advance)
	yoloSkullAlt  = "\uEE15" // Nerd Font v3 fa-skull (full-height monochrome, 1-cell advance)
)

func yoloANSI(m RowMeta, frame int) string {
	if m.YoloPending != "" {
		if (frame/4)%2 == 0 {
			return "1;93"
		}
		return "2;33"
	}
	return "1;93"
}

func yoloGlyph(cfg config.Config) string {
	switch strings.ToLower(strings.TrimSpace(cfg.YoloIcon)) {
	case "", "plain", "default":
		return yoloSkull
	case "nerd", "nf", "nerdfont":
		return yoloSkullNerd
	case "skull":
		return yoloSkullAlt
	default:
		return strings.TrimSpace(cfg.YoloIcon)
	}
}

var registry = []column{
	{"host", "Host", 8, false, "machine the session runs on (blank for local)"},
	{"status", "Status", 10, false, "merged status: needs-you / working / crashed"},
	{"lifecycle", "Life", 13, false, "display lifecycle: working-live / waiting-live / done-resident / concluded"},
	{"archived", "Arch", 4, false, "archived session marker"},
	{"harness", "Harness", 11, false, "the agent tool (claude, codex, ...)"},
	{"state", "State", 5, false, "live / idle / crashed marker"},
	{"spin", "", spinColumnWidth, false, "status indicator: needs-you / unread / working"},
	{"activity", "Act", 10, false, "what the session is doing right now"},
	{"yolo", "YOLO", 4, false, "YOLO: permission bypass reported or requested at launch"},
	{"name", "Session", 36, false, "session name, or transcript title when unnamed"},
	{"run", "Run", 10, false, "the run (group) it belongs to"},
	{"tags", "Tags", 18, false, "labels attached to the session"},
	{"model", "Model", 12, false, "the model in use"},
	{"effort", "Eff", 6, false, "reasoning effort level"},
	{"opened", "Last opened", 11, true, "last opened through ax; ? means unrecorded"},
	{"age", "Updated", 9, true, "time since last conversation activity"},
	{"ctx", "Ctx%", 4, true, "percentage of the context window used"},
	{"ctx_ratio", "Ctx ratio", 11, true, "context tokens used/window, e.g. 21K/128K"},
	{"cost", "Cost", 8, true, "dollars spent so far"},
	{"tokens", "Tokens", 9, true, "tokens in / out"},
	{"dir", "Dir", 24, false, "working directory"},
	{"win", "Target", 14, false, "mux address of the session's pane"},
	{"title", "Title", 80, false, "latest turn summary"},
	{"id", "ID", 8, false, "session id (first 8 chars)"},
}

func (c column) cell(s session.Session, db models.DB, m RowMeta, w, frame int) string {
	nonAgent := s.NonAgent || m.NonAgent
	switch c.key {
	case "host":
		return Clip(s.Host, w)
	case "status":
		return statusCell(m, frame)
	case "lifecycle":
		if nonAgent {
			return ANSI("2", "pane")
		}
		return lifecycleCell(displayLife(m))
	case "archived":
		if m.Archived && !nonAgent {
			return ANSI("2", "yes")
		}
		return ""
	case "harness":
		return Clip(harnessBadge(s), w)
	case "state":
		if nonAgent {
			return ANSI("2", "pane")
		}
		return stateCell(m.State)
	case "spin":
		if nonAgent {
			return ""
		}
		return StatusIcon(m, frame)
	case "activity":
		if nonAgent {
			return ""
		}
		return activityCell(m)
	case "yolo":
		if !nonAgent && (m.Yolo || m.YoloPending != "") {
			return ANSI(yoloANSI(m, frame), yoloSkull)
		}
		return ""
	case "name":
		return Clip(displayName(s), w)
	case "tags":
		if nonAgent {
			return ""
		}
		return tagsCell(s.Labels, w)
	case "model":
		if nonAgent {
			return ""
		}
		m := SessionModelLabel(s)
		if m == "?" || strings.HasPrefix(m, "<") {
			return ANSI("2", m)
		}
		return m
	case "opened":
		if nonAgent {
			return ""
		}
		return ANSI("2", openedAge(s.LastOpened))
	case "age":
		if nonAgent {
			if !s.Last.IsZero() {
				return ANSI("2", Age(s.Last))
			}
			return ""
		}
		if at := ActivityTime(s, m); !at.IsZero() {
			return ageColor(at, Age(at))
		}
		return ANSI("2", UpdatedAge(s, m))
	case "ctx", "ctx_ratio":
		if nonAgent {
			return ""
		}
		cell, f := contextMetric(c.key, s, db, m)
		if len(cell) > w {
			return "" // A truncated denominator would show a different limit.
		}
		switch {
		case f >= 0.85:
			return ANSI("1;31", cell)
		case f >= 0.6:
			return ANSI("33", cell)
		}
		return cell
	case "cost":
		if nonAgent {
			return ""
		}
		cell := costStr(s, db)
		switch v := Cost(s, db); {
		case v >= 100:
			return ANSI("1;33", cell)
		case v >= 10:
			return ANSI("33", cell)
		case v <= 0:
			return ANSI("2", cell)
		}
		return cell
	case "tokens":
		if nonAgent {
			return ""
		}
		if s.InTok == 0 && s.OutTok == 0 {
			return ANSI("2", "-")
		}
		return ANSI("2", HumanTok(s.InTok)) + "/" + HumanTok(s.OutTok)
	case "dir":
		if m.DirGone {
			return ANSI("1;33", "!"+tildeTail(s.Dir, w-1))
		}
		return dirCell(s.Dir, w)
	case "win":
		target := m.Locator
		if nonAgent && m.LocationPath != "" && (target == "" || target == s.LivePane) {
			target = m.LocationPath
		}
		return ANSI("36", winTarget(target, w))
	case "title":
		return title(s)
	case "id":
		return ANSI("2", s.ID[:min(8, len(s.ID))])
	}
	if key, ok := strings.CutPrefix(c.key, "tag:"); ok {
		if nonAgent {
			return ""
		}
		return Clip(session.LabelValue(s.Labels, key), w)
	}
	return c.text(s, m)
}

func (c column) text(s session.Session, m RowMeta) string {
	switch c.key {
	case "host":
		return HostLabel(s.Host)
	case "harness":
		return harnessBadgePlain(s)
	case "name":
		return displayName(s)
	case "run":
		return s.Group
	case "tags":
		return strings.Join(s.Labels, " ")
	case "model":
		if s.NonAgent || m.NonAgent {
			return ""
		}
		return SessionModelLabel(s)
	case "effort":
		if s.NonAgent || m.NonAgent {
			return ""
		}
		return s.Effort
	case "dir":
		return s.Dir
	case "win":
		return cmp.Or(m.LocationPath, m.Locator)
	case "title":
		return s.Title
	case "id":
		return s.ID
	}
	if key, ok := strings.CutPrefix(c.key, "tag:"); ok {
		return session.LabelValue(s.Labels, key)
	}
	return ""
}

func (c column) less(a, b session.Session, db models.DB, meta map[string]RowMeta) bool {
	var am, bm RowMeta
	switch c.key {
	case "status", "lifecycle", "archived", "state", "spin", "activity", "yolo", "win", "ctx", "ctx_ratio":
		am, bm = meta[session.Key(a)], meta[session.Key(b)]
	}
	switch c.key {
	case "status":
		return statusRank(am) < statusRank(bm)
	case "lifecycle":
		return lifecycleRank(displayLife(am)) < lifecycleRank(displayLife(bm))
	case "archived":
		return am.Archived && !bm.Archived
	case "state":
		return stateRank(am.State) < stateRank(bm.State)
	case "spin", "activity":
		return activityRank(am.Activity) < activityRank(bm.Activity)
	case "yolo":
		return am.Yolo && !bm.Yolo
	case "opened":
		return a.LastOpened.Before(b.LastOpened)
	case "age":
		if !a.Last.IsZero() && !b.Last.IsZero() {
			return a.Last.Before(b.Last)
		}
		return ActivityTime(a, meta[session.Key(a)]).Before(ActivityTime(b, meta[session.Key(b)]))
	case "ctx", "ctx_ratio":
		af := readContext(a, db, am).fraction(c.key)
		bf := readContext(b, db, bm).fraction(c.key)
		return af < bf
	case "cost":
		return Cost(a, db) < Cost(b, db)
	case "tokens":
		return (a.InTok + a.OutTok) < (b.InTok + b.OutTok)
	}
	return c.text(a, am) < c.text(b, bm)
}

type ColInfo struct {
	Key            string `json:"key"`
	Label          string `json:"label"`
	Header         string `json:"header"`
	Help           string `json:"help"`
	Width          int    `json:"width"`
	Desc           bool   `json:"desc"`
	DefaultVisible bool   `json:"default_visible"`
}

func colDisplayLabel(c column) string { return cmp.Or(c.label, strings.ToUpper(c.key)) }

func AllColumns(cfg config.Config) []ColInfo {
	return orderedColumns(cfg, nil)
}

func orderedColumns(cfg config.Config, order []string) []ColInfo {
	defaults := defaultColumns()
	order = append(order, defaults...)
	for _, c := range registry {
		order = append(order, c.key)
	}
	order = append(order, cfg.Columns...)
	for _, cd := range cfg.ColumnDefaults {
		order = append(order, cd.Key)
	}
	seen := map[string]bool{}
	var out []ColInfo
	for _, key := range order {
		key = ColKey(key)
		c, ok := columnSpec(key)
		if !ok || seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, ColInfo{
			Key: key, Label: colDisplayLabel(c), Header: c.label, Help: c.help, Width: c.width, Desc: c.desc,
			DefaultVisible: slices.Contains(defaults, key) || strings.HasPrefix(key, "tag:"),
		})
	}
	return out
}

func ColKey(s string) string { return colKeyAlias(strings.ToLower(strings.TrimSpace(s))) }

func statusCell(m RowMeta, frame int) string { return runtimeCell(m, frame, false) }

func runtimeCell(m RowMeta, frame int, footer bool) string {
	if m.NonAgent {
		if footer {
			return ANSI("2", "non-agent pane")
		}
		return ANSI("2", "pane")
	}
	if cell := waitingCell(m.Waiting, footer); cell != "" {
		return cell
	}
	failed, done, crash, inactive := "✗ failed", "✓ done", "crash", ""
	if footer {
		failed, done, crash, inactive = "failed", "done", "crashed", "inactive"
	}
	switch {
	case m.Failed:
		return ANSI("1;31", failed)
	case m.Done:
		return ANSI("1;36", done)
	case m.Activity == state.Working:
		if footer && frame >= 0 {
			return ANSI("32", spinner[frame%len(spinner)]+" working")
		}
		return ANSI("32", "working")
	case m.Detached && m.State == state.Live:
		return ANSI("2", "detached")
	case m.State == state.Live:
		return ANSI("2", "idle")
	case m.State == state.Crash:
		if footer {
			return ANSI("1;31", crash)
		}
		return ANSI("1;33", crash)
	}
	if inactive != "" {
		return ANSI("2", inactive)
	}
	return ""
}

func statusRank(m RowMeta) int {
	if m.NonAgent {
		return 7
	}
	switch {
	case m.Waiting != "":
		return 0
	case m.Failed:
		return 1
	case m.Done:
		return 2
	case m.Activity == state.Working:
		return 3
	case m.State == state.Live:
		return 4
	case m.State == state.Crash:
		return 5
	}
	return 6
}

func stateCell(state string) string {
	return rankedCell(state, stateRank(state), [2]string{"1;32", "1;33"})
}
func stateRank(value string) int { return pairRank(value, state.Live, state.Crash) }

func pairRank(value, first, second string) int {
	switch value {
	case first:
		return 0
	case second:
		return 1
	}
	return 2
}

func rankedCell(value string, rank int, colors [2]string) string {
	if rank < len(colors) {
		return ANSI(colors[rank], value)
	}
	return ""
}

type statusStyle struct {
	label, color string
	rank         int
}

var lifecycleStyles = map[string]statusStyle{
	state.LifecycleLive:           {"live", "1;32", 0},
	state.DisplayLiveWorking:      {"working-live", "1;32", 0},
	state.DisplayLiveWaiting:      {"waiting-live", "1;36", 1},
	state.DisplayLiveDoneResident: {"done-resident", "1;36", 2},
	state.LifecycleCrashed:        {"crashed", "1;33", 3},
	state.LifecycleConcluded:      {"concluded", "1;36", 4},
	state.LifecycleDormant:        {"dormant", "2", 5},
}

func LifecycleLabel(life string) string {
	if style, ok := lifecycleStyles[life]; ok {
		return style.label
	}
	return ""
}

func lifecycleCell(life string) string {
	if style, ok := lifecycleStyles[life]; ok {
		return ANSI(style.color, style.label)
	}
	return ""
}

func waitingCell(waiting string, footer bool) string {
	switch waiting {
	case "done":
		if footer {
			return ANSI("1;32", "✓ review ready")
		}
		return ANSI("1;32", "✓ review")
	case "input":
		if footer {
			return ANSI("1;31", "needs input")
		}
		return ANSI("1;31", "needs you")
	case "auth":
		return ANSI("1;33", "needs auth")
	case "children":
		return ANSI("1;36", "waiting")
	}
	return ""
}

func displayLife(m RowMeta) string {
	return cmp.Or(m.DisplayPhase, m.Lifecycle)
}

func lifecycleRank(life string) int {
	if style, ok := lifecycleStyles[life]; ok {
		return style.rank
	}
	return 6
}

func StatusIcon(m RowMeta, frame int) string {
	if m.NonAgent {
		return ""
	}
	switch {
	case m.Unread && (m.Waiting == "input" || m.Waiting == "auth"):
		return ANSI("1;31", "●")
	case m.Unread:
		return ANSI("1;33", "●")
	case m.Activity == state.Working:
		return ANSI("1;32", spinner[frame%len(spinner)])
	}
	return ""
}

func activityCell(m RowMeta) string {
	if cell := waitingCell(m.Waiting, false); cell != "" {
		return cell
	}
	if m.Failed {
		return ANSI("1;31", "failed")
	}
	if m.Done {
		return ANSI("1;36", "done")
	}
	if m.Activity == state.Idle && m.Detached {
		return ANSI("2", "detached")
	}
	return rankedCell(m.Activity, activityRank(m.Activity), [2]string{"1;32", "2"})
}

func FooterState(m RowMeta, frame int) string { return runtimeCell(m, frame, true) }

func FooterLine(m RowMeta, lastOutput time.Time, frame int) string {
	if m.NonAgent && lastOutput.IsZero() {
		return FooterState(m, frame)
	}
	return FooterState(m, frame) + ANSI("2", "  ·  "+lastOutputAge(lastOutput))
}

func lastOutputAge(t time.Time) string {
	if t.IsZero() {
		return "no output yet"
	}
	a := Age(t)
	if a == "now" {
		return "last output just now"
	}
	return "last output " + a + " ago"
}

func displayName(s session.Session) string {
	if s.Name != "" {
		return s.Name
	}
	return title(s)
}

func activityRank(a string) int { return pairRank(a, state.Working, state.Idle) }

var defaultOrder = []string{"harness", "name", "dir", "age", "ctx"}

const defaultSortKey = "age"

func defaultColumns() []string {
	cols := append([]string(nil), defaultOrder...)
	if os.Getenv("TMUX") != "" || os.Getenv("ZELLIJ") != "" {
		cols = append(cols, "win")
	}
	return cols
}

func WithDefaultColumns(cfg config.Config) config.Config {
	if len(cfg.Columns) == 0 {
		cfg.Columns = defaultColumns()
	}
	return cfg
}

func colKeyAlias(key string) string {
	if key == "updated" {
		return "age"
	}
	if key == "group" {
		return "run"
	}
	return key
}

func hasCol(keys []string, name string) bool {
	name = colKeyAlias(name)
	return slices.ContainsFunc(keys, func(k string) bool {
		k = ColKey(k)
		return k == name || name == "tag:" && (k == "tags" || strings.HasPrefix(k, "tag:"))
	})
}

func WithHostColumn(cfg config.Config) config.Config {
	keys := WithDefaultColumns(cfg).Columns
	if hasCol(keys, "host") {
		return cfg
	}
	cfg.Columns = append([]string{"host"}, keys...)
	return cfg
}

var (
	layoutCacheMu sync.Mutex
	layoutCache   = map[string][]column{}
)

const maxLayoutCache = 64

func layout(cfg config.Config) []column {
	keys := cfg.Columns
	if len(keys) == 0 {
		keys = defaultColumns()
	}
	cacheKey := strings.Join(keys, ",")
	if len(cfg.ColWidths) > 0 {
		var b strings.Builder
		b.WriteString("|w:")
		for _, k := range keys {
			if w, ok := cfg.ColWidths[ColKey(k)]; ok && w > 0 {
				fmt.Fprintf(&b, "%s=%d,", k, w)
			}
		}
		cacheKey += b.String()
	}
	layoutCacheMu.Lock()
	if v, ok := layoutCache[cacheKey]; ok {
		layoutCacheMu.Unlock()
		return v
	}
	layoutCacheMu.Unlock()
	var out []column
	for _, k := range keys {
		if c, ok := columnSpec(ColKey(k)); ok {
			out = append(out, c)
		}
	}
	if len(out) == 0 {
		for _, k := range defaultColumns() {
			c, _ := columnSpec(k)
			out = append(out, c)
		}
	}
	if len(cfg.ColWidths) > 0 {
		for i := range out {
			if w, ok := cfg.ColWidths[out[i].key]; ok && w > 0 {
				out[i].width = w
			}
		}
	}
	layoutCacheMu.Lock()
	if len(layoutCache) >= maxLayoutCache {
		clear(layoutCache)
	}
	layoutCache[cacheKey] = out
	layoutCacheMu.Unlock()
	return out
}

func columnSpec(key string) (column, bool) {
	if tag, ok := strings.CutPrefix(key, "tag:"); ok && tag != "" {
		return column{key: key, label: strings.ToUpper(tag), width: 14, help: "value of the " + tag + " label"}, true
	}
	for _, c := range registry {
		if c.key == key {
			return c, true
		}
	}
	return column{}, false
}

func NumCols(cfg config.Config) int { return len(layout(cfg)) }

func DefaultSortCol(cfg config.Config) int { return ColumnIndex(cfg, defaultSortKey) }

func columnAt(cfg config.Config, col int) column {
	cols := layout(cfg)
	if col >= 0 && col < len(cols) {
		return cols[col]
	}
	return column{}
}

func DefaultDescFor(cfg config.Config, col int) bool { return col < 0 || columnAt(cfg, col).desc }
func ColumnKey(cfg config.Config, col int) string    { return columnAt(cfg, col).key }

func ColumnIndex(cfg config.Config, key string) int {
	key = ColKey(key)
	for i, c := range layout(cfg) {
		if c.key == key {
			return i
		}
	}
	return -1
}

func ColumnNaturalWidth(cfg config.Config, db models.DB, s session.Session, m RowMeta, col int) int {
	c := columnAt(cfg, col)
	if c.key == "yolo" && (m.Yolo || m.YoloPending != "") {
		return max(4, Width(yoloGlyph(cfg))+2)
	}
	return Width(c.cell(s, db, m, 4096, 0))
}

func ColumnLabel(cfg config.Config, col int) string { return colDisplayLabel(columnAt(cfg, col)) }

func ColumnFilterText(cfg config.Config, db models.DB, s session.Session, m RowMeta, col int) string {
	c := columnAt(cfg, col)
	switch c.key {
	case "status":
		return StripANSI(statusCell(m, 0))
	case "lifecycle":
		if s.NonAgent || m.NonAgent {
			return "pane"
		}
		return displayLife(m)
	case "archived":
		if !s.NonAgent && !m.NonAgent && (m.Archived || s.Archived) {
			return "yes"
		}
		return ""
	case "state":
		if s.NonAgent || m.NonAgent {
			return "pane"
		}
		return m.State
	case "spin":
		if s.NonAgent || m.NonAgent {
			return ""
		}
		return m.Activity
	case "activity":
		if s.NonAgent || m.NonAgent {
			return ""
		}
		return StripANSI(activityCell(m))
	case "yolo":
		if !s.NonAgent && !m.NonAgent && (m.Yolo || m.YoloPending != "") {
			return "yolo bypass"
		}
		return ""
	case "opened":
		if s.NonAgent || m.NonAgent {
			return ""
		}
		return openedAge(s.LastOpened) + " " + TurnTime(s.LastOpened)
	case "age":
		if s.NonAgent || m.NonAgent {
			if s.Last.IsZero() {
				return ""
			}
			return Age(s.Last)
		}
		return UpdatedAge(s, m)
	case "ctx", "ctx_ratio":
		if s.NonAgent || m.NonAgent {
			return ""
		}
		text, _ := contextMetric(c.key, s, db, m)
		return text
	case "cost":
		if s.NonAgent || m.NonAgent {
			return ""
		}
		return costStr(s, db)
	case "tokens":
		if s.NonAgent || m.NonAgent {
			return ""
		}
		if s.InTok == 0 && s.OutTok == 0 {
			return "-"
		}
		return fmt.Sprintf("%s/%s %d/%d", HumanTok(s.InTok), HumanTok(s.OutTok), s.InTok, s.OutTok)
	case "dir":
		return strings.TrimSpace(TildePath(s.Dir) + " " + s.Dir)
	case "win":
		return strings.TrimSpace(winTarget(m.Locator, 0) + " " + m.LocationPath)
	case "title":
		return cmp.Or(s.Title, "(no title)")
	default:
		return c.text(s, m)
	}
}

func Row(cfg config.Config, db models.DB, s session.Session, m RowMeta, frame int) string {
	cols := layout(cfg)
	parts := make([]string, len(cols))
	for i, c := range cols {
		v := c.cell(s, db, m, c.width, frame)
		if c.key == "yolo" && v != "" {
			style := yoloANSI(m, frame)
			if cfg.LargeSkullFont && c.width >= 2 {
				// The local badge font slices one scaled monochrome outline across whole
				// cells. Use two tiles for even widths and three for odd widths
				// so neither the center nor the cell advance is rounded away.
				glyph := "\U0010ed20\U0010ed21"
				if c.width%2 == 1 {
					glyph = "\U0010ed22\U0010ed23\U0010ed24"
				}
				v = ANSI(style, glyph)
			} else if glyph := yoloGlyph(cfg); glyph != yoloSkull {
				v = ANSI(style, glyph)
			}
			v = centerBadge(v, c.width)
		}
		if (m.History || m.NonAgent || s.NonAgent) && c.key != "spin" {
			v = StripANSI(v)
		}
		if i < len(cols)-1 {
			v = Pad(v, c.width)
		}
		parts[i] = v
	}
	row := strings.Join(parts, " ")
	if m.NonAgent || s.NonAgent {
		return dimRow(row, nonAgentStyleCode())
	}
	if m.History {
		return dimRow(row, "2;90")
	}
	if m.Archived {
		row = dimRow(row, "2")
	}
	return row
}

func centerBadge(text string, width int) string {
	return Pad(spaces(max(0, (width-Width(text))/2))+text, width)
}

func dimRow(s, code string) string {
	dim := stylePrefix(code)
	return dim + strings.ReplaceAll(s, "\x1b[0m", "\x1b[0m"+dim) + "\x1b[0m"
}

func ColumnWidth(cfg config.Config, index int) int { return columnAt(cfg, index).width }

func ColumnAt(cfg config.Config, x int) int {
	if x < 0 {
		return -1
	}
	cols := layout(cfg)
	for i, col := range cols {
		if x < col.width || i == len(cols)-1 {
			return i
		}
		x -= col.width + 1
	}
	return -1
}

func Columns(cfg config.Config, selected, sortCol int, desc bool) string {
	cols := layout(cfg)
	arrow := "▴"
	if desc {
		arrow = "▾"
	}
	parts := make([]string, len(cols))
	for i, c := range cols {
		lab := c.label
		if c.key == "opened" && c.width < 12 {
			lab = "Opened"
		}
		if i == sortCol && c.key != "yolo" {
			lab = Clip(lab, c.width-1) + arrow
		}
		lab = Pad(lab, c.width)
		if i == selected {
			lab = ANSI("1;4;36", lab)
		} else {
			lab = ANSI("2", lab)
		}
		parts[i] = lab
	}
	separator := ANSI("90", "│")
	return strings.Join(parts, separator) + separator
}

type sortKeyKind uint8

const (
	sortKeyText sortKeyKind = iota
	sortKeyInt
	sortKeyFloat
	sortKeyTime
)

type sortEntry struct {
	idx int
	i   int
	f   float64
	t   time.Time
	s   string
}

func Sort(cfg config.Config, ss []session.Session, db models.DB, col int, desc bool, meta map[string]RowMeta) {
	cols := layout(cfg)
	if col >= len(cols) || len(ss) < 2 {
		return
	}
	c := column{key: defaultSortKey}
	if col >= 0 {
		c = cols[col]
	}
	kind := sortKeyText
	entries := make([]sortEntry, len(ss))
	for idx, s := range ss {
		e := sortEntry{idx: idx}
		var m RowMeta
		switch c.key {
		case "status", "lifecycle", "archived", "state", "spin", "activity", "yolo", "win", "ctx", "ctx_ratio", "age":
			m = meta[session.Key(s)]
		}
		switch c.key {
		case "status":
			kind, e.i = sortKeyInt, statusRank(m)
		case "lifecycle":
			kind, e.i = sortKeyInt, lifecycleRank(displayLife(m))
		case "archived":
			kind = sortKeyInt
			if !m.Archived {
				e.i = 1
			}
		case "state":
			kind, e.i = sortKeyInt, stateRank(m.State)
		case "spin", "activity":
			kind, e.i = sortKeyInt, activityRank(m.Activity)
		case "yolo":
			kind = sortKeyInt
			if !m.Yolo {
				e.i = 1
			}
		case "opened":
			kind, e.t = sortKeyTime, s.LastOpened
		case "age":
			kind, e.t = sortKeyTime, ActivityTime(s, m)
		case "ctx", "ctx_ratio":
			kind, e.f = sortKeyFloat, readContext(s, db, m).fraction(c.key)
		case "cost":
			kind, e.f = sortKeyFloat, Cost(s, db)
		case "tokens":
			kind, e.i = sortKeyInt, s.InTok+s.OutTok
		default:
			kind, e.s = sortKeyText, c.text(s, m)
		}
		entries[idx] = e
	}
	less := func(a, b sortEntry) bool {
		switch kind {
		case sortKeyInt:
			return a.i < b.i
		case sortKeyFloat:
			return a.f < b.f
		case sortKeyTime:
			return a.t.Before(b.t)
		default:
			return a.s < b.s
		}
	}
	sort.SliceStable(entries, func(i, j int) bool {
		if desc {
			return less(entries[j], entries[i])
		}
		return less(entries[i], entries[j])
	})
	ordered := make([]session.Session, len(ss))
	for i, e := range entries {
		ordered[i] = ss[e.idx]
	}
	copy(ss, ordered)
}

type Metrics struct {
	ShowCost bool
	Sessions int
	Total    int
	Live     int
	Panes    int
	Cost     float64
}

const (
	HostLocal   = "local"
	HostOnline  = "online"
	HostOffline = "offline"
	HostNoAx    = "no ax"
	HostStale   = "old ax"
	HostPending = "pending"
)

type HostStatus struct {
	Name     string
	State    string
	Sessions int
}

func MachineTag(h HostStatus) string {
	return ANSI("1;36", "▸") + " " + hostSeg(h)
}

func hostSeg(h HostStatus) string {
	switch h.State {
	case HostOnline, HostLocal:
		return ANSI("1;32", h.Name) + " " + ANSI("2", fmt.Sprintf("%d", h.Sessions))
	case HostOffline:
		return ANSI("1;31", h.Name+" offline")
	case HostNoAx:
		return ANSI("1;33", h.Name+" no ax")
	case HostStale:
		return ANSI("1;33", h.Name+" old ax")
	case HostPending:
		return ANSI("2", h.Name+" …")
	}
	return h.Name
}

func CostShort(c float64) string {
	switch {
	case c >= 1000:
		return fmt.Sprintf("$%.1fk", c/1000)
	case c >= 1:
		return fmt.Sprintf("$%.0f", c)
	default:
		return fmt.Sprintf("$%.2f", c)
	}
}

func NavbarBrand() string {
	return ANSI("1", " ax") + ANSI("2", " "+build.Display())
}

func NavbarPrefix(mode string) string {
	modeText := ""
	if mode != "NORMAL" && mode != "LOADING" {
		modeText = modeBadge(mode, " "+mode+" ")
	}
	return NavbarBrand() + modeText + "  "
}

func Navbar(mode string, m Metrics, state string, width int) string {
	prefix := NavbarPrefix(mode)
	count, detail := "", ""
	if mode != "LOADING" {
		count = fmt.Sprintf("%d sessions", m.Total)
		if m.Sessions != m.Total {
			count = fmt.Sprintf("%d/%d sessions", m.Sessions, m.Total)
		}
		if m.Live > 0 {
			detail = fmt.Sprintf(" · %d live", m.Live)
		}
		if m.Panes > 0 {
			noun := "panes"
			if m.Panes == 1 {
				noun = "pane"
			}
			detail += fmt.Sprintf(" · %d %s", m.Panes, noun)
		}
		if m.ShowCost {
			detail += " · " + CostShort(m.Cost)
		}
	}
	room := width - Width(prefix+state) - 2
	if Width(count+detail) > room {
		detail = ""
	}
	body := prefix + state
	if count != "" && Width(count) <= room {
		body = Pad(body, width-Width(count+detail)-1) + " " + ANSI("2", count+detail)
	}
	return Fit(body, width)
}

func modeBadge(mode, badge string) string {
	color := "1;36"
	switch mode {
	case "VISUAL":
		color = "1;35"
	case "INSERT":
		color = "1;32"
	}
	return ANSI(color, badge)
}

func TextFile(cfg config.Config, s session.Session) string {
	if s.Host != "" {
		return ""
	}
	for _, h := range cfg.Harnesses {
		if h.Name == s.Harness {
			if h.Format == "opencode" {
				return s.File
			}
			return textcache.Ensure(h.Format, s.File)
		}
	}
	return s.File
}

func Preview(cfg config.Config, db models.DB, s session.Session) string {
	var format string
	for _, h := range cfg.Harnesses {
		if h.Name == s.Harness {
			format = h.Format
		}
	}
	if format == "" {
		return ""
	}

	if s.Host != "" {
		return previewHeader(s, db) + "\n" + strings.Repeat("─", 60) +
			"\n\nremote session on " + s.Host
	}
	if format == "opencode" {
		return sanitizePreviewFile(s.File)
	}
	var b strings.Builder
	b.WriteString(previewHeader(s, db) + "\n")
	b.WriteString(ANSI("90", strings.Repeat("─", 60)) + "\n")
	date := ""
	for _, t := range session.RecentTextForSession(format, s.ID, s.File, 12, true) {
		who, style := cmp.Or(t.Role, "?"), "2"
		switch t.Role {
		case "user":
			who, style = "you", "1;36"
		case "assistant":
			who, style = "agent", "1"
		case "error":
			who, style = "Request failed", "1;31"
		case "tool", "toolResult":
			who, style = "tool", "2"
		}
		stamp := "?"
		if !t.Time.IsZero() {
			local := t.Time.Local()
			day := local.Format("2006-01-02")
			stamp = local.Format("15:04")
			if day != date {
				stamp = TurnTime(t.Time)
				date = day
			}
		}
		text := t.Text
		if t.Role != "error" {
			text = transcriptText(clipLines(text, 6))
		}
		if who == "tool" {
			lines := strings.Split(text, "\n")
			for i, line := range lines {
				lines[i] = ANSI("2", strings.ReplaceAll(line, "\x1b[0m", "\x1b[0m\x1b[2m"))
			}
			text = strings.Join(lines, "\n")
		}
		fmt.Fprintf(&b, "\n%s %s  %s\n", ANSI(style, who), ANSI("2", stamp), text)
	}
	return b.String()
}

// Highlight highlights all case-insensitive occurrences of query in text while
// preserving ANSI escape sequences intact and avoiding slice-bounds bugs.
func Highlight(text, query string) string {
	out, _ := HighlightMatch(text, query)
	return out
}

func HighlightMatch(text, query string) (string, bool) {
	if query == "" || text == "" {
		return text, false
	}
	qRunes := []rune(strings.ToLower(query))
	if len(qRunes) == 0 {
		return text, false
	}
	var b strings.Builder
	matched := false
	i := 0
	for i < len(text) {
		if text[i] == '\x1b' {
			end := ansiSeqEnd(text, i)
			b.WriteString(text[i:end])
			i = end
			continue
		}
		segStart := i
		for i < len(text) && text[i] != '\x1b' {
			i++
		}
		seg := text[segStart:i]
		highlighted, hit := highlightPlain(seg, qRunes)
		if hit {
			matched = true
		}
		b.WriteString(highlighted)
	}
	if !matched {
		return text, false
	}
	return b.String(), true
}

func ansiSeqEnd(s string, start int) int {
	if start+1 >= len(s) {
		return start + 1
	}
	switch s[start+1] {
	case '[': // CSI
		for i := start + 2; i < len(s); i++ {
			if s[i] >= 0x40 && s[i] <= 0x7e {
				return i + 1
			}
		}
		return len(s)
	case ']': // OSC
		for i := start + 2; i < len(s); i++ {
			if s[i] == '\a' {
				return i + 1
			}
			if s[i] == '\x1b' && i+1 < len(s) && s[i+1] == '\\' {
				return i + 2
			}
		}
		return len(s)
	default:
		return start + 2
	}
}

func highlightPlain(seg string, qRunes []rune) (string, bool) {
	runes := []rune(seg)
	if len(runes) < len(qRunes) {
		return seg, false
	}
	var b strings.Builder
	hit := false
	i := 0
	for i <= len(runes)-len(qRunes) {
		ok := true
		for j, qr := range qRunes {
			if unicode.ToLower(runes[i+j]) != qr {
				ok = false
				break
			}
		}
		if ok {
			if !hit {
				b.Grow(len(seg) + 16)
				b.WriteString(string(runes[:i]))
				hit = true
			}
			b.WriteString("\x1b[7m")
			b.WriteString(string(runes[i : i+len(qRunes)]))
			b.WriteString("\x1b[0m")
			i += len(qRunes)
		} else {
			if hit {
				b.WriteRune(runes[i])
			}
			i++
		}
	}
	if !hit {
		return seg, false
	}
	b.WriteString(string(runes[i:]))
	return b.String(), true
}

func sanitizePreviewFile(path string) string {
	const maxPreviewBytes = 2 << 20
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	buf := make([]byte, maxPreviewBytes+1)
	n, _ := f.Read(buf)
	if n == 0 {
		return ""
	}
	truncated := n > maxPreviewBytes
	if truncated {
		n = maxPreviewBytes
	}
	text := strings.Map(func(r rune) rune {
		if r != '\n' && r != '\t' && unicode.IsControl(r) {
			return -1
		}
		return r
	}, StripANSI(string(buf[:n])))
	if truncated {
		text += "\n…"
	}
	return text
}

func previewHeader(s session.Session, db models.DB) string {
	last := "no output yet"
	if at := ActivityTime(s, RowMeta{}); !at.IsZero() {
		age := Age(at)
		last = "last " + age + " ago"
		if age == "now" {
			last = "active now"
		}
	}

	who := ANSI(hueFor(s.Harness), s.Harness)
	if s.Model != "" {
		who += ANSI("2", " · "+s.Model)
	}
	if s.Name != "" {
		who = ANSI("1;36", s.Name) + " · " + who
	}
	if len(s.Labels) > 0 {
		parts := make([]string, len(s.Labels))
		for i, l := range s.Labels {
			parts[i] = colorLabel(l)
		}
		who += "\ntags: " + strings.Join(parts, " ")
	}
	usage := fmt.Sprintf("%s · in %s out %s", last, HumanTok(s.InTok), HumanTok(s.OutTok))
	if pct, _ := contextMetric("ctx", s, db, RowMeta{}); pct != "" {
		usage += " · ctx " + pct
	}
	h := who + "\n" + dirCell(s.Dir, Width(TildePath(s.Dir))) + "\n" + ANSI("2", usage+" · "+costStr(s, db))
	if !s.LastOpened.IsZero() {
		h += "\nlast opened: " + s.LastOpened.Local().Format("2006-01-02 15:04:05 MST")
	}

	if s.Group != "" {
		h += "\n" + ANSI("1;36", "run "+s.Group)
	}
	return h
}

func Cost(s session.Session, db models.DB) float64 {
	if s.UsageIncomplete {
		return -1
	}
	if s.HasCost {
		return s.Cost
	}
	info, ok := db.Lookup(s.Model)
	if !ok {
		return -1
	}
	return (float64(s.InTok)*info.Input + float64(s.OutTok)*info.Output +
		float64(s.CacheReadT)*info.CacheRead + float64(s.CacheWriteT)*info.CacheWrite) / 1e6
}

func NewWindowTitle(dir, harness, backend string) string {
	if backend != "tmux" && backend != "herdr-app" {
		return harness
	}
	if len(dir) >= 2 && dir[1] == ':' {
		dir = strings.ReplaceAll(dir[2:], `\`, "/")
	} else if strings.HasPrefix(dir, `\\`) {
		dir = strings.ReplaceAll(dir, `\`, "/")
	}
	dir = strings.TrimRight(dir, "/")
	project := dir[strings.LastIndexByte(dir, '/')+1:]
	if project == "" || project == "." || project == ".." {
		return harness
	}
	if harness == "" {
		return project
	}
	return project + "-" + harness
}

func WindowTitle(s session.Session, backend string) string {
	var title string
	if backend == "tmux" || backend == "herdr-app" {
		if name := strings.TrimSpace(strings.Join(strings.FieldsFunc(s.Name, unicode.IsControl), " ")); name != "" {
			return name
		}
		title = NewWindowTitle(s.Dir, s.Harness, backend)
	} else {
		dir := s.Dir
		if len(dir) >= 2 && dir[1] == ':' {
			dir = strings.ReplaceAll(dir[2:], `\`, "/")
		} else if strings.HasPrefix(dir, `\\`) {
			dir = strings.ReplaceAll(dir, `\`, "/")
		}
		dir = strings.TrimRight(dir, "/")
		title = dir[strings.LastIndexByte(dir, '/')+1:] + "·" + s.Harness
	}
	if s.Host != "" {
		title = s.Host + ":" + title
	}
	if s.Group != "" {
		title = s.Group + "/" + title
	}
	return title
}

func title(s session.Session) string {
	if s.Title != "" {
		return Clip(s.Title, 80)
	}
	return "(no title)"
}

func SessionModelLabel(s session.Session) string {
	model := cmp.Or(s.Model, "?")
	if s.ModelProvider != "" {
		return s.ModelProvider + " / " + model
	}
	return model
}

func HostLabel(h string) string {
	return cmp.Or(h, "local")
}

func costStr(s session.Session, db models.DB) string {
	cost := Cost(s, db)
	if cost < 0 {
		return "-"
	}
	switch {
	case cost == 0:
		return "$0"
	case cost < 0.01:
		return "<1¢"
	}
	return fmt.Sprintf("$%.2f", cost)
}

func TurnTime(t time.Time) string {
	if t.IsZero() {
		return "?"
	}
	return t.Local().Format("2006-01-02 15:04")
}

func openedAge(t time.Time) string {
	a := Age(t)
	if a == "?" || a == "now" {
		return a
	}
	return a + " ago"
}

func Age(t time.Time) string {
	if t.IsZero() {
		return "?"
	}
	d := time.Since(t)
	if d < time.Minute {
		return "now"
	}
	return HumanDuration(d)
}

func HumanDuration(d time.Duration) string {
	switch {
	case d == 0:
		return "-"
	case d < time.Minute:
		return fmt.Sprintf("%ds", int(d.Seconds()))
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	case d < 24*time.Hour:
		return fmt.Sprintf("%dh", int(d.Hours()))
	default:
		return fmt.Sprintf("%dd", int(d.Hours()/24))
	}
}

func HumanTok(n int) string {
	switch {
	case n >= 1_000_000:
		return fmt.Sprintf("%.1fM", float64(n)/1e6)
	case n >= 1000:
		return fmt.Sprintf("%.0fk", float64(n)/1e3)
	default:
		return fmt.Sprintf("%d", n)
	}
}

const asciiSpaces = "                                                                " +
	"                                                                " +
	"                                                                " +
	"                                                                "

func spaces(n int) string {
	if n <= 0 {
		return ""
	}
	if n <= len(asciiSpaces) {
		return asciiSpaces[:n]
	}
	return strings.Repeat(" ", n)
}

func isPlainASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < 0x20 || s[i] > 0x7e {
			return false
		}
	}
	return true
}

// isSafeWidth1Rune matches common standalone 1-cell UI glyphs that cannot
// combine with adjacent characters or alter East Asian width.
func isSafeWidth1Rune(r rune) bool {
	switch r {
	case '·', '…', '↻', '─', '│', '╭', '╮', '╰', '╯', '▌', '●', '▸', '▴', '▾', '✓', '✗', '❯':
		return true
	}
	return r >= 0x2800 && r <= 0x28FF
}

// fastANSIWidth computes the terminal cell width when s contains only
// printable ASCII, CSI escape sequences, and standalone 1-cell UI runes.
func fastANSIWidth(s string) (int, bool) {
	w := 0
	for i := 0; i < len(s); {
		b := s[i]
		if b >= 0x20 && b <= 0x7e {
			w++
			i++
			continue
		}
		if b == '\x1b' && i+1 < len(s) && s[i+1] == '[' {
			j := i + 2
			for j < len(s) && s[j] >= 0x20 && s[j] <= 0x3f {
				j++
			}
			if j < len(s) && s[j] >= 0x40 && s[j] <= 0x7e {
				i = j + 1
				continue
			}
			return 0, false
		}
		if b >= utf8.RuneSelf {
			r, size := utf8.DecodeRuneInString(s[i:])
			if isSafeWidth1Rune(r) {
				w++
				i += size
				continue
			}
		}
		return 0, false
	}
	return w, true
}

// fastTruncate truncates s to n cells (with optional tail) when s contains
// only printable ASCII, CSI sequences, and standalone 1-cell UI runes.
func fastTruncate(s string, n int, tail string) (string, bool) {
	if n == 0 {
		return "", true
	}
	target := n
	if tail != "" {
		tw := Width(tail)
		if tw > n {
			return "", false
		}
		target = n - tw
	}
	w := 0
	hasESC := false
	cut := 0
	for i := 0; i < len(s); {
		b := s[i]
		if b >= 0x20 && b <= 0x7e {
			w++
			i++
			if w == target {
				cut = i
			}
			continue
		}
		if b == '\x1b' && i+1 < len(s) && s[i+1] == '[' {
			j := i + 2
			for j < len(s) && s[j] >= 0x20 && s[j] <= 0x3f {
				j++
			}
			if j < len(s) && s[j] >= 0x40 && s[j] <= 0x7e {
				hasESC = true
				i = j + 1
				continue
			}
			return "", false
		}
		if b >= utf8.RuneSelf {
			r, size := utf8.DecodeRuneInString(s[i:])
			if isSafeWidth1Rune(r) {
				w++
				i += size
				if w == target {
					cut = i
				}
				continue
			}
		}
		return "", false
	}
	if w <= n {
		return s, true
	}
	if hasESC {
		if target == 0 {
			return "", false
		}
		return s[:cut] + tail + "\x1b[0m", true
	}
	return s[:cut] + tail, true
}

// fastNormalizedClip checks whether s needs no whitespace collapsing and
// computes its cell width and clip offset in one pass.
func fastNormalizedClip(s string, n int) (string, bool) {
	if len(s) == 0 {
		return "", true
	}
	if s[0] == ' ' || s[len(s)-1] == ' ' {
		return "", false
	}
	w := 0
	hasESC := false
	cut := 0
	target := n - 1
	prevSpace := false
	for i := 0; i < len(s); {
		b := s[i]
		if b >= 0x20 && b <= 0x7e {
			if b == ' ' {
				if prevSpace {
					return "", false
				}
				prevSpace = true
			} else {
				prevSpace = false
			}
			w++
			i++
			if w == target {
				cut = i
			}
			continue
		}
		prevSpace = false
		if b == '\x1b' && i+1 < len(s) && s[i+1] == '[' {
			j := i + 2
			for j < len(s) && s[j] >= 0x30 && s[j] <= 0x3f {
				j++
			}
			if j < len(s) && s[j] >= 0x40 && s[j] <= 0x7e {
				hasESC = true
				i = j + 1
				continue
			}
			return "", false
		}
		if b >= utf8.RuneSelf {
			r, size := utf8.DecodeRuneInString(s[i:])
			if isSafeWidth1Rune(r) {
				w++
				i += size
				if w == target {
					cut = i
				}
				continue
			}
		}
		return "", false
	}
	if w <= n {
		return s, true
	}
	if target <= 0 {
		if hasESC {
			return "", false
		}
		return "…", true
	}
	if hasESC {
		return s[:cut] + "\x1b[0m…", true
	}
	return s[:cut] + "…", true
}

func Pad(s string, n int) string {
	n = max(n, 0)
	w := Width(s)
	switch {
	case w > n:
		trimmed := Fit(s, n)
		return trimmed + spaces(max(0, n-Width(trimmed)))
	case w < n:
		return s + spaces(n-w)
	}
	return s
}

func Width(s string) int {
	if w, ok := fastANSIWidth(s); ok {
		return w
	}
	return terminal.StringWidth(s)
}

// ScreenText makes a mux capture safe to print in the picker or CLI.
func ScreenText(screen string) string {
	text := strings.Map(func(r rune) rune {
		if r != '\n' && r != '\t' && unicode.IsControl(r) {
			return -1
		}
		return r
	}, StripANSI(screen))
	if text = strings.TrimRight(text, " \t\n"); text == "" {
		return "No terminal output"
	}
	return text
}

func StripANSI(s string) string {
	if !strings.ContainsRune(s, '\x1b') {
		return s
	}
	return terminal.Strip(s)
}

func Clip(s string, n int) string {
	if n <= 0 {
		return ""
	}
	if out, ok := fastNormalizedClip(s, n); ok {
		return out
	}
	s = strings.Join(strings.Fields(s), " ")
	if Width(s) <= n {
		return s
	}
	return Fit(s, n-1) + "…"
}

func Truncate(s string, n int, tail string) string {
	n = max(n, 0)
	if out, ok := fastTruncate(s, n, tail); ok {
		return out
	}
	if Width(s) <= n {
		return s
	}
	if n == 0 {
		return ""
	}
	cut := terminal.Truncate(s, n, tail)
	if strings.ContainsRune(s, '\x1b') {
		return cut + "\x1b[0m"
	}
	return cut
}

func Fit(s string, n int) string {
	return Truncate(s, n, "")
}

func CellWindow(s string, offset, width int) string {
	if width <= 0 {
		return ""
	}
	if offset <= 0 {
		return Fit(s, width)
	}
	if isPlainASCII(s) {
		if offset >= len(s) {
			return ""
		}
		return s[offset:min(len(s), offset+width)]
	}
	right := offset + width
	prefix := ""
	if Width(terminal.Truncate(s, offset, "")) < offset && Width(s) > offset {
		prefix = " "
		offset++
	}
	cut := prefix + terminal.Cut(s, offset, right)
	if strings.ContainsRune(s, '\x1b') {
		return cut + "\x1b[0m"
	}
	return cut
}

func clipLines(s string, n int) string {
	lines := strings.Split(s, "\n")
	if len(lines) > n {
		lines = append(lines[:n], "…")
	}
	return strings.Join(lines, "\n")
}

var (
	homeCacheMu  sync.Mutex
	homeCacheEnv string
	homeCacheDir string
)

func cachedHomeDir() string {
	envKey := os.Getenv("HOME") + "\x00" + os.Getenv("USERPROFILE")
	homeCacheMu.Lock()
	defer homeCacheMu.Unlock()
	if homeCacheDir != "" && homeCacheEnv == envKey {
		return homeCacheDir
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	homeCacheEnv, homeCacheDir = envKey, home
	return home
}

func TildePath(p string) string {
	if p == "" {
		return "(no dir)"
	}
	if home := cachedHomeDir(); home != "" && home != "/" && home != `\` {
		if p == home {
			return "~"
		}
		sep := string(os.PathSeparator)
		if rest, ok := strings.CutPrefix(p, home+sep); ok {
			return "~" + sep + rest
		}
		if sep != "/" {
			if rest, ok := strings.CutPrefix(p, home+"/"); ok {
				return "~/" + rest
			}
		}
	}
	return p
}

func dirCell(dir string, w int) string {
	p := tildeTail(dir, w)
	i := strings.LastIndexByte(p, '/')
	if i < 0 || i == len(p)-1 {
		return p
	}
	return ANSI("2", p[:i+1]) + p[i+1:]
}

func tagsCell(labels []string, w int) string {
	var b strings.Builder
	used := 0
	for i, l := range labels {
		sep := min(i, 1)
		used += sep
		width := Width(l)
		truncated := width > w-used
		if truncated && w-used < 2 {
			break
		}
		cell := colorLabel(l)
		if truncated {
			cell = Fit(cell, w-used-1) + ANSI("2", "…")
		}
		if sep > 0 {
			b.WriteByte(' ')
		}
		b.WriteString(cell)
		used += width
		if truncated {
			break
		}
	}
	return b.String()
}

func colorLabel(l string) string {
	if k, v, ok := strings.Cut(l, "="); ok {
		return ANSI("2", k+"=") + ANSI(hueFor(v), v)
	}
	return ANSI(hueFor(l), l)
}

func tildeTail(p string, n int) string {
	if n <= 0 {
		return ""
	}
	p = TildePath(p)
	if Width(p) <= n {
		return p
	}
	if n == 1 {
		return "…"
	}
	return "…" + lastCells(p, n-1)
}

func winTarget(loc string, w int) string {
	if loc == "" {
		return ""
	}

	if c := strings.IndexByte(loc, ':'); c >= 0 {
		if d := strings.IndexByte(loc[c:], '.'); d >= 0 {
			loc = loc[:c+d]
		}
	}
	if w <= 0 || Width(loc) <= w {
		return loc
	}
	c := strings.IndexByte(loc, ':')
	if c < 0 {
		return terminal.Truncate(loc, w, "…")
	}
	tail := loc[c:]
	if Width(tail)+1 >= w {
		return terminal.Truncate(tail, w, "…")
	}
	room := w - Width(tail) - 1
	return "…" + lastCells(loc[:c], room) + tail
}

func lastCells(s string, n int) string {
	if n <= 0 {
		return ""
	}
	if isPlainASCII(s) {
		if len(s) <= n {
			return s
		}
		return s[len(s)-n:]
	}
	total := Width(s)
	if total <= n {
		return s
	}
	return terminal.Cut(s, total-n, total)
}

func ANSI(code, s string) string {
	code = paletteCode(code)
	if code != "" {
		return "\x1b[" + code + "m" + s + "\x1b[0m"
	}
	return s
}
