package finder

import (
	"cmp"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"maps"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/agentswitch-org/ax/internal/axql"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/keys"
	"github.com/agentswitch-org/ax/internal/retention"
	"github.com/agentswitch-org/ax/internal/service"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/view"
)

const (
	defaultAXQLPageSize        = 25
	axqlQueryTimeout           = 15 * time.Second
	axqlTranscriptQueryTimeout = 60 * time.Second
	axqlConfirmTimeout         = 60 * time.Second
	axqlBatchTimeout           = 30 * time.Second
	axqlTranscriptBatchTimeout = 120 * time.Second
	axqlRefreshTimeout         = 5 * time.Second
	axqlRefreshMinInterval     = 3 * time.Second
	axqlMaxCollectPages        = 20
	axqlBusyStatusDelay        = 120 * time.Millisecond
)

type pickerViewSnapshot struct {
	saved         bool
	scope         scopeMode
	archive       retention.ArchiveFilter
	hostFilter    string
	groupFilter   string
	mode          int
	committed     int
	query         string
	filterCol     int
	filterKey     string
	locSelected   locationRow
	locMuxFilter  string
	locHostFilter string
	locQuery      string
	locFocused    bool
	top, left     int
	focus         pickerFocus
	cursorRef     rowRef
	marks         map[string]bool
}

type axqlFilterState struct {
	active      bool
	host        string
	relative    bool
	query       string
	savedName   string
	keys        map[string]bool
	keyOrder    []string
	staleCount  int
	ownerCounts map[string]int
	refreshErr  string
	prev        pickerViewSnapshot
}

type axqlRefreshResult struct {
	gen      uint64
	keys     map[string]bool
	keyOrder []string
	err      error
}

// stripTerminalEscapes removes 7-bit ESC and 8-bit C1 CSI, OSC, DCS, APC, PM,
// SOS, and 2-byte ESC sequences (both terminated and unterminated) so untrusted
// strings cannot inject terminal control sequences or leave escape payloads behind.
func stripTerminalEscapes(s string) string {
	s = view.StripANSI(s)
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); {
		if s[i] == '\x1b' {
			if i+1 >= len(s) {
				break
			}
			next := s[i+1]
			switch next {
			case '[': // CSI: ESC [ params final
				i += 2
				for i < len(s) && s[i] >= 0x20 && s[i] <= 0x3f {
					i++
				}
				if i < len(s) && s[i] >= 0x40 && s[i] <= 0x7e {
					i++
				}
			case ']', 'P', 'X', '^', '_': // OSC / DCS / SOS / PM / APC: until BEL, ST, or EOF
				i += 2
				i = skipEscapeStringPayload(s, i)
			default:
				i += 2
			}
			continue
		}
		r, sz := utf8.DecodeRuneInString(s[i:])
		switch r {
		case '\u009b': // 8-bit C1 CSI
			i += sz
			for i < len(s) && s[i] >= 0x20 && s[i] <= 0x3f {
				i++
			}
			if i < len(s) && s[i] >= 0x40 && s[i] <= 0x7e {
				i++
			}
		case '\u009d', '\u0090', '\u0098', '\u009e', '\u009f': // 8-bit C1 OSC/DCS/SOS/PM/APC
			i += sz
			i = skipEscapeStringPayload(s, i)
		default:
			b.WriteString(s[i : i+sz])
			i += sz
		}
	}
	return b.String()
}

func skipEscapeStringPayload(s string, i int) int {
	for i < len(s) {
		if s[i] == 0x07 {
			return i + 1
		}
		if s[i] == '\x1b' && i+1 < len(s) && s[i+1] == '\\' {
			return i + 2
		}
		r, sz := utf8.DecodeRuneInString(s[i:])
		if r == '\u009c' { // 8-bit C1 ST
			return i + sz
		}
		i += sz
	}
	return i
}

// sanitizeAXQLDisplay strips ANSI/CSI/OSC/C1 sequences, control characters, and
// bidirectional overrides so untrusted terminal content renders safely on one line.
func sanitizeAXQLDisplay(s string) string {
	s = stripTerminalEscapes(s)
	s = strings.ReplaceAll(s, "\r\n", " ")
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		switch {
		case r == '\r' || r == '\n' || r == '\t' || r == '\v' || r == '\f' || r == '\u0085' || r == '\u2028' || r == '\u2029':
			b.WriteByte(' ')
		case isUnsafeTerminalRune(r):
			continue
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}

// sanitizeAXQLQueryText cleans pasted or loaded query text while preserving
// newlines for multiline editing.
func sanitizeAXQLQueryText(s string) string {
	s = stripTerminalEscapes(s)
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = strings.ReplaceAll(s, "\r", "\n")
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		switch {
		case r == '\n':
			b.WriteByte('\n')
		case r == '\t':
			b.WriteString("  ")
		case isUnsafeTerminalRune(r):
			continue
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}

func isUnsafeTerminalRune(r rune) bool {
	if r == utf8.RuneError || r == 0 || r == 0x1b || r == 0x7f {
		return true
	}
	if unicode.IsControl(r) {
		return true
	}
	switch r {
	case '\u061c', '\u200e', '\u200f', '\u2028', '\u2029', '\ufeff':
		return true
	}
	return (r >= '\u202a' && r <= '\u202e') || (r >= '\u2066' && r <= '\u2069')
}

func formatAXQLValue(v any) string {
	if v == nil {
		return "NULL"
	}
	switch x := v.(type) {
	case string:
		return sanitizeAXQLDisplay(x)
	case bool:
		if x {
			return "true"
		}
		return "false"
	case int:
		return strconv.Itoa(x)
	case int64:
		return strconv.FormatInt(x, 10)
	case uint64:
		return strconv.FormatUint(x, 10)
	case float32:
		f := float64(x)
		if math.IsNaN(f) || math.IsInf(f, 0) {
			return strconv.FormatFloat(f, 'g', -1, 32)
		}
		return strconv.FormatFloat(f, 'f', -1, 32)
	case float64:
		if math.IsNaN(x) || math.IsInf(x, 0) {
			return strconv.FormatFloat(x, 'g', -1, 64)
		}
		return strconv.FormatFloat(x, 'f', -1, 64)
	case json.Number:
		return sanitizeAXQLDisplay(x.String())
	case time.Time:
		if x.IsZero() {
			return "NULL"
		}
		return x.UTC().Format("2006-01-02 15:04:05Z")
	case []string:
		return sanitizeAXQLDisplay(strings.Join(x, ", "))
	default:
		return sanitizeAXQLDisplay(fmt.Sprint(v))
	}
}

// sanitizeAXQLPreviewValue formats a cell value for the detail preview pane,
// preserving newlines for multi-line fields (such as messages.content) while
// stripping terminal escapes, BiDi overrides, and control runes and bounding
// giant values so untrusted or huge rows cannot stall the UI loop.
func sanitizeAXQLPreviewValue(v any, maxBytes int) string {
	if s, ok := v.(string); ok {
		truncated := false
		if maxBytes > 0 && len(s) > maxBytes {
			s = s[:clampByteCursor(s, maxBytes)]
			truncated = true
		}
		clean := sanitizeAXQLQueryText(s)
		if truncated {
			return clean + " … (truncated)"
		}
		return clean
	}
	out := formatAXQLValue(v)
	if maxBytes > 0 && len(out) > maxBytes {
		return out[:clampByteCursor(out, maxBytes)] + " … (truncated)"
	}
	return out
}

// Picker filter state integration.

func (p *picker) axqlQueryPageSize() int {
	if p.axqlPageSize > 0 {
		return clamp(p.axqlPageSize, 1, service.MaxAXQLPageSize)
	}
	return defaultAXQLPageSize
}

func (p *picker) axqlRefreshMinEvery() time.Duration {
	if p.axqlRefreshInterval > 0 {
		return p.axqlRefreshInterval
	}
	return axqlRefreshMinInterval
}

func (p *picker) axqlQueryTimeoutDur() time.Duration {
	return p.axqlStatementTimeoutDur(false)
}

func (p *picker) axqlStatementTimeoutDur(transcript bool) time.Duration {
	if p != nil && p.axqlQueryTimeout > 0 {
		return p.axqlQueryTimeout
	}
	if transcript {
		return axqlTranscriptQueryTimeout
	}
	return axqlQueryTimeout
}

func (p *picker) axqlConfirmTimeoutDur() time.Duration {
	if p != nil && p.axqlQueryTimeout > 0 {
		return p.axqlQueryTimeout
	}
	return axqlConfirmTimeout
}

func (p *picker) axqlBatchTimeoutDur() time.Duration {
	return p.axqlBatchTimeoutFor(false)
}

func (p *picker) axqlBatchTimeoutFor(transcript bool) time.Duration {
	if p != nil && p.axqlBatchTimeout > 0 {
		return p.axqlBatchTimeout
	}
	if transcript {
		return axqlTranscriptBatchTimeout
	}
	return axqlBatchTimeout
}

func (p *picker) axqlBusyDelayDur() time.Duration {
	if p != nil && p.axqlBusyDelay > 0 {
		return p.axqlBusyDelay
	}
	return axqlBusyStatusDelay
}

func (p *picker) axqlConfig() config.Config {
	if p == nil {
		return config.Config{}
	}
	return p.Config
}

func (p *picker) axqlParseLimits() axql.Limits {
	return service.AXQLParseLimitsFor(p.axqlConfig())
}

func (p *picker) axqlMaxResultRows() int {
	return p.axqlConfig().AXQL.EffectiveMaxResultRows()
}

func axqlMaxCollectPagesFor(maxRows, pageSize int) int {
	if pageSize <= 0 {
		pageSize = service.MaxAXQLPageSize
	}
	if maxRows <= 0 {
		maxRows = config.DefaultAXQLMaxResultRows
	}
	return max(axqlMaxCollectPages, (maxRows+pageSize-1)/pageSize+1)
}

func axqlStatementRequiresTranscriptFor(cfg config.Config, sql string) bool {
	q, err := axql.ParseWithOptions(sql, axql.ParseOptions{Limits: service.AXQLParseLimitsFor(cfg)})
	return err == nil && q.Kind() == axql.StmtSelect && q.RequiresTranscript()
}

func (p *picker) axqlStatementRequiresTranscript(sql string) bool {
	return axqlStatementRequiresTranscriptFor(p.axqlConfig(), sql)
}

func axqlStatementRequiresTranscript(sql string) bool {
	return axqlStatementRequiresTranscriptFor(config.Config{}, sql)
}

// axqlPreSaveKey returns the verified UUID that service.AXQL emits for a live
// pre-save Pi/OMP pane whose picker row still keeps its native pane handle.
func (p *picker) axqlPreSaveKey(s *session.Session) string {
	if s == nil || s.Host != "" {
		return ""
	}
	sk := sessionKey(s)
	if p.Targets != nil {
		if id := p.Targets.PreSave[sk]; id != "" && id != sk {
			return id
		}
	}
	if s.LivePane != "" {
		if vid := p.SessionID(*s); vid != "" && vid != sk {
			return vid
		}
	}
	return ""
}

func (p *picker) exactSessionForAXQLKey(key string) (session.Session, string) {
	if key == "" {
		return session.Session{}, "Selected row has no Session key — press r to refresh"
	}
	var matched session.Session
	found := 0
	for i := range p.Sessions {
		s := &p.Sessions[i]
		if s.NonAgent {
			continue
		}
		if p.dismissed != nil && p.dismissed[p.dismissal(s)] {
			continue
		}
		if sessionKey(s) == key || (s.Host == "" && p.axqlPreSaveKey(s) == key) {
			matched = *s
			found++
		}
	}
	switch found {
	case 0:
		return session.Session{}, fmt.Sprintf("Session %s is no longer available in the picker — press r to refresh", sanitizeAXQLDisplay(key))
	case 1:
		return matched, ""
	default:
		return session.Session{}, fmt.Sprintf("Session %s is ambiguous in the picker — refresh before opening", sanitizeAXQLDisplay(key))
	}
}

func validAXQLKey(k string) bool {
	return k != "" && strings.TrimSpace(k) == k
}

func axqlResponseIsAggregated(resp service.AXQLResponse, rs *axqlResultSet) bool {
	return resp.Aggregated || (rs != nil && rs.aggregated)
}

// axqlRowSessionKeys returns the unambiguous owning Session keys for a
// non-aggregated Session-bearing SELECT page. It strictly reads
// resp.SessionKeys and never falls back to resp.Keys.
func axqlRowSessionKeys(resp service.AXQLResponse, aggregated bool) ([]string, error) {
	if aggregated || resp.Aggregated {
		if len(resp.SessionKeys) > 0 {
			return nil, errors.New("unexpected Session keys on grouped or aggregate AXQL result")
		}
		return nil, errors.New("grouped or aggregate AXQL results do not own individual Sessions")
	}
	if !axql.HasSessionOwner(resp.Entity) {
		if len(resp.SessionKeys) > 0 {
			return nil, fmt.Errorf("unexpected Session keys on non-owning AXQL entity %q", resp.Entity)
		}
		return nil, fmt.Errorf("only non-aggregated SELECT from sessions, messages, session_activity, or session_locations can filter the Sessions picker (got %q)", resp.Entity)
	}
	if len(resp.Rows) == 0 {
		if len(resp.SessionKeys) != 0 {
			return nil, errors.New("malformed AXQL page: Session keys present for 0 rows")
		}
		return nil, nil
	}
	if len(resp.SessionKeys) != len(resp.Rows) {
		return nil, errors.New("incomplete AXQL page: missing Session keys")
	}
	for _, k := range resp.SessionKeys {
		if !validAXQLKey(k) {
			return nil, errors.New("incomplete AXQL page: invalid Session key")
		}
	}
	return resp.SessionKeys, nil
}

func validateAXQLGenericResult(entity string, resp service.AXQLResponse) error {
	if entity == "query" && (resp.Kind != string(axql.StmtSelect) || resp.Entity != entity || len(resp.SessionKeys) != 0 ||
		resp.RequiresConfirm || resp.Confirm != "" || resp.Action != "" || resp.Preview != "" || resp.Applied != 0) {
		return errors.New("unexpected identity or action on a generic SQL result")
	}
	return nil
}

func validateAXQLSelectPage(first, pg service.AXQLResponse, isFirst, aggregated bool, receivedBefore int, seenKeys map[string]bool) error {
	if err := validateAXQLGenericResult(first.Entity, pg); err != nil {
		return err
	}
	if pg.Total < 0 {
		return errors.New("inconsistent AXQL page: negative row total; press r to refresh")
	}
	if !isFirst {
		if pg.Kind != first.Kind || pg.Entity != first.Entity || pg.Aggregated != first.Aggregated ||
			pg.Host != first.Host || !slices.Equal(pg.Columns, first.Columns) ||
			!slices.Equal(pg.ColumnTypes, first.ColumnTypes) || !pg.SnapshotAt.Equal(first.SnapshotAt) {
			return fmt.Errorf("%w: query snapshot changed while paging; press r to refresh", service.ErrAXQLStaleCursor)
		}
		if pg.Total != first.Total {
			return fmt.Errorf("%w: result total changed from %d to %d while paging; press r to refresh", service.ErrAXQLStaleCursor, first.Total, pg.Total)
		}
	}
	if pg.HasMore && pg.NextCursor == "" {
		return errors.New("incomplete AXQL result: additional pages exist without a cursor; press r to refresh")
	}
	if !pg.HasMore && pg.NextCursor != "" {
		return errors.New("inconsistent AXQL page: cursor returned without has_more; press r to refresh")
	}
	if pg.NextCursor != "" && len(pg.Rows) == 0 {
		return errors.New("AXQL paging stalled with remaining cursor; press r to refresh")
	}
	received := receivedBefore + len(pg.Rows)
	if received > pg.Total {
		return fmt.Errorf("inconsistent AXQL page: received %d rows exceeding total %d; press r to refresh", received, pg.Total)
	}
	if pg.NextCursor == "" && received < pg.Total {
		return fmt.Errorf("incomplete AXQL result: received %d of %d rows; press r to refresh", received, pg.Total)
	}
	if pg.NextCursor != "" && received >= pg.Total {
		return fmt.Errorf("inconsistent AXQL page: cursor returned after receiving all %d rows; press r to refresh", pg.Total)
	}
	if len(pg.Keys) != len(pg.Rows) {
		return errors.New("incomplete AXQL page: missing row keys; press r to refresh")
	}
	for _, k := range pg.Keys {
		if !validAXQLKey(k) {
			return errors.New("incomplete AXQL page: invalid row key; press r to refresh")
		}
		if seenKeys != nil {
			if seenKeys[k] {
				return errors.New("inconsistent AXQL paging: duplicate row key across pages; press r to refresh")
			}
			seenKeys[k] = true
		}
	}
	if len(pg.Columns) > 0 {
		for _, row := range pg.Rows {
			if len(row) != len(pg.Columns) {
				return errors.New("malformed AXQL page: row width does not match columns; press r to refresh")
			}
		}
	}
	isAgg := aggregated || pg.Aggregated
	if isAgg || !axql.HasSessionOwner(pg.Entity) {
		if len(pg.SessionKeys) > 0 {
			return errors.New("malformed AXQL page: unexpected Session keys; press r to refresh")
		}
		return nil
	}
	if _, err := axqlRowSessionKeys(pg, isAgg); err != nil {
		return fmt.Errorf("%v; press r to refresh", err)
	}
	return nil
}

func (p *picker) matchesAXQLFilter(s *session.Session) bool {
	if !p.axqlFilter.active || s == nil || s.NonAgent || p.Meta[sessionKey(s)].NonAgent || !p.locations.queryAllowsHost(s.Host) {
		return false
	}
	if p.dismissed != nil && p.dismissed[p.dismissal(s)] {
		return false
	}
	if !axqlHostAllowsSession(p.axqlFilter.host, s.Host) {
		return false
	}
	if p.axqlFilter.ownerCounts[sessionKey(s)] == 1 {
		return true
	}
	if pre := p.axqlPreSaveKey(s); pre != "" {
		return p.axqlFilter.ownerCounts[pre] == 1
	}
	return false
}

func (p *picker) syncAXQLStale() {
	if !p.axqlFilter.active {
		return
	}
	f := &p.axqlFilter
	f.ownerCounts = p.sessionOwnerCounts(f.host, f.keyOrder)
	f.staleCount = 0
	for _, count := range f.ownerCounts {
		if count != 1 {
			f.staleCount++
		}
	}
	if len(p.marks) == 0 {
		return
	}
	matched := make(map[string]bool, len(p.marks))
	for i := range p.Sessions {
		s := &p.Sessions[i]
		if k := sessionKey(s); p.marks[k] && p.matchesAXQLFilter(s) {
			matched[k] = true
		}
	}
	p.marks = matched
}

func (p *picker) pruneInvisibleMarks() {
	if len(p.marks) == 0 {
		return
	}
	visible := make(map[string]bool, len(p.matches))
	for _, idx := range p.matches {
		if idx >= 0 && idx < len(p.Sessions) {
			visible[sessionKey(&p.Sessions[idx])] = true
		}
	}
	for k := range p.marks {
		if !visible[k] {
			delete(p.marks, k)
		}
	}
}

func (p *picker) axqlPickerFingerprint() uint64 {
	h := fnv.New64a()
	var buf [8]byte
	number := func(n int64) {
		binary.LittleEndian.PutUint64(buf[:], uint64(n))
		_, _ = h.Write(buf[:])
	}
	flags := func(values ...bool) {
		var bits int64
		for _, v := range values {
			bits <<= 1
			if v {
				bits++
			}
		}
		number(bits)
	}
	write := func(s string) {
		_, _ = h.Write([]byte(s))
		_, _ = h.Write([]byte{0})
	}
	for i := range p.Sessions {
		s := &p.Sessions[i]
		sk := sessionKey(s)
		m := p.Meta[sk]
		write(sk)
		write(p.axqlPreSaveKey(s))
		write(s.Name)
		write(s.Title)
		write(s.Harness)
		write(s.Model)
		write(s.Dir)
		write(s.Group)
		write(s.Store)
		write(s.ModelProvider)
		write(s.Effort)
		write(s.Parent)
		write(s.Mode)
		number(int64(len(s.Labels)))
		for _, label := range s.Labels {
			write(label)
		}
		write(s.ManagedRunID)
		if s.ManagedRun != nil {
			write(s.ManagedRun.RunID)
		}
		write(m.ManagedRunID)
		write(m.Lifecycle)
		write(m.DisplayPhase)
		write(m.YoloPending)
		write(m.LocationPath)
		write(m.Mux)
		flags(s.Archived, s.Managed, s.ObservedOnly, s.Subagent, s.UsageIncomplete, s.Bypass,
			m.DirExists, m.Detached, m.Unread, m.PendingPermission, m.Yolo, m.Done, m.Failed)
		number(view.ActivityTime(*s, m).UnixNano())
		number(s.Created.UnixNano())
		number(s.LastOpened.UnixNano())
		number(s.ArchivedAt.UnixNano())
		number(m.StoppedAt.UnixNano())
		number(m.TerminalAt.UnixNano())
		number(p.unread[sk].UnixNano())
		number(int64(s.InTok))
		number(int64(s.OutTok))
		number(int64(s.CtxTok))
		number(int64(s.CtxWindow))
		write(m.State)
		write(m.Activity)
		write(m.Waiting)
		write(m.Locator)
		write(m.LocationKey)
		if p.Targets != nil {
			write(p.Targets.Preferred[sk])
			for _, lk := range p.Targets.Keys[sk] {
				write(lk)
			}
		}
	}
	for _, host := range p.Hosts {
		write(host.Name)
		write(host.State)
		write(host.AXQLKey)
		write(strconv.Itoa(host.Sessions))
	}
	return h.Sum64()
}

func (p *picker) axqlToolbarSegment() string {
	if !p.axqlFilter.active {
		return ""
	}
	label := "axql"
	if p.axqlFilter.savedName != "" {
		label += ":" + sanitizeAXQLDisplay(p.axqlFilter.savedName)
	}
	matched := len(p.axqlFilter.keyOrder)
	present := max(0, matched-p.axqlFilter.staleCount)
	var flags []string
	if p.axqlFilter.staleCount > 0 {
		flags = append(flags, fmt.Sprintf("%d stale", p.axqlFilter.staleCount))
	}
	if p.axqlFilter.refreshErr != "" {
		flags = append(flags, "refresh err")
	}
	if len(flags) > 0 {
		if p.axqlFilter.staleCount > 0 {
			return view.ANSI("1;33", fmt.Sprintf("%s:%d/%d (%s)", label, present, matched, strings.Join(flags, ", ")))
		}
		return view.ANSI("1;33", fmt.Sprintf("%s:%d (%s)", label, matched, strings.Join(flags, ", ")))
	}
	return view.ANSI("1;36", fmt.Sprintf("%s:%d", label, matched))
}

func (p *picker) axqlEmptyLines() []string {
	qKey := cmp.Or(p.km.Key(keys.Query), "the AXQL tab")
	var lines []string
	switch {
	case p.axqlFilter.staleCount > 0 && len(p.axqlFilter.keyOrder) == p.axqlFilter.staleCount:
		msg := fmt.Sprintf("All %d AXQL-matched session%s are no longer present (stale)", p.axqlFilter.staleCount, plural(p.axqlFilter.staleCount))
		hint := fmt.Sprintf("Press %s to refresh query or Esc to restore previous view", qKey)
		lines = []string{view.ANSI("1;33", msg), view.ANSI("2", hint)}
	case strings.TrimSpace(p.query) != "" && (p.mode != mNormal || p.committed != 0):
		lines = []string{
			view.ANSI("2", "No AXQL-filtered sessions match this search"),
			view.ANSI("2", "Press Esc to clear search, then Esc again to restore previous view"),
		}
	default:
		lines = []string{
			view.ANSI("2", "No sessions match the active AXQL filter"),
			view.ANSI("2", fmt.Sprintf("Press %s to edit query or Esc to restore previous view", qKey)),
		}
	}
	if p.axqlFilter.refreshErr != "" {
		lines = append(lines, view.ANSI("1;33", "Refresh error: "+p.axqlFilter.refreshErr))
	}
	return lines
}

func (p *picker) captureViewSnapshot() pickerViewSnapshot {
	return pickerViewSnapshot{
		saved:         true,
		scope:         p.scope,
		archive:       p.archive,
		hostFilter:    p.hostFilter,
		groupFilter:   p.groupFilter,
		mode:          p.mode,
		committed:     p.committed,
		query:         p.query,
		filterCol:     p.filterCol,
		filterKey:     p.filterKey,
		locSelected:   p.locations.selected,
		locMuxFilter:  p.locations.muxFilter,
		locHostFilter: p.locations.hostFilter,
		locQuery:      p.locations.query,
		locFocused:    p.locations.focused,
		top:           p.top,
		left:          p.listLeft,
		focus:         p.captureFocus(),
		cursorRef:     p.cursorRef(),
		marks:         maps.Clone(p.marks),
	}
}

func (p *picker) applyAXQLFilter(query, savedName, host string, keyOrder []string) {
	prev := p.axqlFilter.prev
	if !p.axqlFilter.active || !prev.saved {
		prev = p.captureViewSnapshot()
	}
	keySet := make(map[string]bool, len(keyOrder))
	dedup := make([]string, 0, len(keyOrder))
	for _, k := range keyOrder {
		if k == "" || keySet[k] {
			continue
		}
		keySet[k] = true
		dedup = append(dedup, k)
	}
	p.axqlRefreshGen++
	p.axqlRefreshDirty = false
	p.axqlLastRefresh = time.Now()
	// A conservative hint only: false positives merely refresh sooner.
	upper := strings.ToUpper(query)
	p.axqlFilter = axqlFilterState{
		active:    true,
		host:      host,
		relative:  strings.Contains(upper, "CURRENT_DATE") || strings.Contains(upper, "NOW") || strings.Contains(upper, "AGO"),
		query:     query,
		savedName: savedName,
		keys:      keySet,
		keyOrder:  dedup,
		prev:      prev,
	}
	p.mode, p.committed, p.query = mNormal, 0, ""
	p.locations.focused, p.locations.typing = false, false
	p.previewFocused = false
	p.clearVisual()
	p.recomputeFromTop()
	p.pruneInvisibleMarks()
	p.axqlCatalogFP = p.axqlPickerFingerprint()

	present := max(0, len(dedup)-p.axqlFilter.staleCount)
	if p.axqlFilter.staleCount > 0 {
		p.flash(fmt.Sprintf("AXQL filter: %d/%d session%s (%d stale) · Esc restores", present, len(dedup), plural(len(dedup)), p.axqlFilter.staleCount))
	} else {
		p.flash(fmt.Sprintf("AXQL filter: %d session%s · Esc restores", len(dedup), plural(len(dedup))))
	}
}

func (p *picker) resetAXQLState() {
	p.axqlFilter = axqlFilterState{}
	p.axqlRefreshGen++
	p.axqlRefreshDirty = false
	p.axqlCatalogFP = 0
	p.axqlLastRefresh = time.Time{}
}

func (p *picker) exitAXQLFilterPreserving(override string) {
	if !p.axqlFilter.active {
		return
	}
	prev := p.axqlFilter.prev
	p.axqlRefreshGen++
	p.axqlRefreshDirty = false
	p.axqlFilter = axqlFilterState{}
	p.clearVisual()
	if !prev.saved {
		return
	}
	if override != "state" {
		p.scope = prev.scope
		p.archive = prev.archive
	}
	if override != "host" {
		p.hostFilter = prev.hostFilter
		p.locations.hostFilter = prev.locHostFilter
	}
	if override != "group" {
		p.groupFilter = prev.groupFilter
	}
	if override != "mux" {
		p.locations.muxFilter = prev.locMuxFilter
	}
	if override != "location" && p.queryLocationPrev == nil && p.queryHostPrev == nil {
		p.locations.query = prev.locQuery
		p.locations.typing = false
		p.locations.rebuild()
		if prev.locSelected != (locationRow{}) && slices.Contains(p.locations.rows, prev.locSelected) {
			p.locations.selectRow(prev.locSelected)
		} else {
			p.locations.selectRow(locationRow{})
		}
	}
}

func (p *picker) clearAXQLFilter() bool {
	if !p.axqlFilter.active {
		return false
	}
	prev := p.axqlFilter.prev
	p.axqlRefreshGen++
	p.axqlRefreshDirty = false
	p.axqlFilter = axqlFilterState{}
	p.clearVisual()
	p.marks = map[string]bool{}
	if prev.saved {
		p.scope = prev.scope
		p.archive = prev.archive
		p.hostFilter = prev.hostFilter
		p.groupFilter = prev.groupFilter
		p.mode = mNormal
		p.committed = prev.committed
		p.query = prev.query
		p.filterCol = prev.filterCol
		p.filterKey = prev.filterKey
		p.restoreQueryCursor(prev)
	} else {
		p.recompute()
	}
	p.flash("AXQL filter cleared · restored previous view")
	return true
}

// Relative time can change membership without a single catalog event.
// Also reconcile periodically for service-only data absent from picker rows.
func (p *picker) tickAXQLRefresh(now time.Time) {
	if !p.axqlFilter.active || p.axqlRefreshInFlight {
		return
	}
	elapsed := now.Sub(p.axqlLastRefresh)
	if elapsed < p.axqlRefreshMinEvery() {
		return
	}
	if p.axqlFilter.relative || elapsed >= 30*time.Second {
		p.kickAXQLRefresh(true)
	} else if p.axqlRefreshDirty {
		p.kickAXQLRefresh(false)
	}
}

func (p *picker) kickAXQLRefresh(force bool) {
	if !p.axqlFilter.active || p.axqlFilter.query == "" || p.AXQL == nil || p.axqlRefreshReady == nil {
		return
	}
	fp := p.axqlPickerFingerprint()
	if !force && fp == p.axqlCatalogFP && p.axqlFilter.refreshErr == "" {
		p.axqlRefreshDirty = false
		return
	}
	if p.axqlRefreshInFlight {
		p.axqlRefreshDirty = true
		return
	}
	if !force && !p.axqlLastRefresh.IsZero() && time.Since(p.axqlLastRefresh) < p.axqlRefreshMinEvery() {
		p.axqlRefreshDirty = true
		return
	}
	p.axqlRefreshInFlight = true
	p.axqlRefreshDirty = false
	p.axqlLastRefresh = time.Now()
	p.axqlCatalogFP = fp
	gen := p.axqlRefreshGen
	cfg := p.axqlConfig()
	req := pickerAXQLRequest(p.axqlFilter.query, p.axqlFilter.host)
	runFn := p.AXQL
	ready := p.axqlRefreshReady
	done := p.done
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), axqlRefreshTimeout)
		defer cancel()
		keys, err := collectAllAXQLSessionKeysFor(ctx, cfg, runFn, req)
		keySet := make(map[string]bool, len(keys))
		for _, k := range keys {
			keySet[k] = true
		}
		res := axqlRefreshResult{gen: gen, keys: keySet, keyOrder: keys, err: err}
		select {
		case ready <- res:
		case <-done:
		default:
		}
	}()
}

func (p *picker) applyAXQLRefresh(ar axqlRefreshResult) {
	p.axqlRefreshInFlight = false
	if !p.axqlFilter.active || ar.gen != p.axqlRefreshGen {
		if p.axqlFilter.active && p.axqlRefreshDirty {
			p.kickAXQLRefresh(false)
		}
		return
	}
	p.axqlLastRefresh = time.Now()
	if ar.err != nil {
		p.axqlFilter.refreshErr = sanitizeAXQLDisplay(ar.err.Error())
		p.notice = view.ANSI("1;33", "AXQL refresh failed: "+p.axqlFilter.refreshErr)
		return
	}
	p.axqlFilter.refreshErr = ""
	if strings.Contains(view.StripANSI(p.notice), "AXQL refresh failed:") {
		p.notice = ""
	}
	p.axqlFilter.keys = ar.keys
	p.axqlFilter.keyOrder = ar.keyOrder
	p.recomputeKeeping(p.cursorRef())
	p.pruneInvisibleMarks()
	if p.axqlRefreshDirty {
		p.kickAXQLRefresh(false)
	}
}

func pickerAXQLRequest(query, host string) service.AXQLRequest {
	if host == "local" {
		return service.AXQLRequest{Query: query, LocalOnly: true, AllowCallerMux: true}
	}
	return service.AXQLRequest{Query: query, Peer: host, AllowCallerMux: true}
}

func collectAllAXQLSessionKeys(ctx context.Context, runFn func(context.Context, service.AXQLRequest, bool) (service.AXQLResponse, error), req service.AXQLRequest) ([]string, error) {
	return collectAllAXQLSessionKeysFor(ctx, config.Config{}, runFn, req)
}

func collectAllAXQLSessionKeysFor(ctx context.Context, cfg config.Config, runFn func(context.Context, service.AXQLRequest, bool) (service.AXQLResponse, error), req service.AXQLRequest) ([]string, error) {
	q, err := axql.ParseReadOnlySelect(req.Query, axql.ParseOptions{Limits: service.AXQLParseLimitsFor(cfg)})
	if err != nil {
		return nil, err
	}
	if q.Aggregated() || !axql.HasSessionOwner(q.Entity()) {
		return nil, errors.New("only Session-owned AXQL rows can filter the Sessions picker")
	}

	maxRows := cfg.AXQL.EffectiveMaxResultRows()
	req.PageSize = service.MaxAXQLPageSize
	maxPages := axqlMaxCollectPagesFor(maxRows, req.PageSize)

	seen := map[string]bool{}
	seenKeys := map[string]bool{}
	seenCursors := map[string]bool{}
	var ordered []string
	var first service.AXQLResponse
	received := 0
	for page := range maxPages {
		resp, err := runFn(ctx, req, false)
		if err != nil {
			return nil, err
		}
		if resp.Entity != q.Entity() {
			return nil, errors.New("AXQL filter source changed; run the query again")
		}
		rowKeys, keyErr := axqlRowSessionKeys(resp, false)
		if keyErr != nil {
			return nil, keyErr
		}
		if page == 0 {
			first = resp
		}
		if err := validateAXQLSelectPage(first, resp, page == 0, false, received, seenKeys); err != nil {
			return nil, err
		}
		received += len(resp.Rows)
		if resp.Total > maxRows || received > maxRows {
			return nil, fmt.Errorf("AXQL result matched %d rows, exceeding active max_result_rows limit of %d; narrow WHERE clause", max(resp.Total, received), maxRows)
		}
		for _, k := range rowKeys {
			if !seen[k] {
				seen[k] = true
				ordered = append(ordered, k)
			}
		}
		if resp.NextCursor == "" {
			return ordered, nil
		}
		if seenCursors[resp.NextCursor] {
			return nil, errors.New("AXQL paging cursor repeated; re-run query")
		}
		seenCursors[resp.NextCursor] = true
		req.Cursor = resp.NextCursor
	}
	return nil, fmt.Errorf("AXQL result exceeded collection limit (%d pages); narrow WHERE clause", maxPages)
}

func (p *picker) refreshAXQLInventory(remote bool) bool {
	load := p.Reindex
	if !remote && p.ReindexLocal != nil {
		load = p.ReindexLocal
	}
	if load == nil {
		return false
	}
	if p.reindexInFlight {
		p.reindexReady = make(chan HostUpdate, 1)
		p.reindexInFlight = false
	}
	p.applyReindex(p.reindexTaskWith(load)())
	return true
}

func (p *picker) refreshAfterAXQLMutation() {
	if p.refreshAXQLInventory(false) {
		return
	}
	if p.axqlFilter.active && p.AXQL != nil {
		ctx, cancel := context.WithTimeout(context.Background(), axqlRefreshTimeout)
		defer cancel()
		req := pickerAXQLRequest(p.axqlFilter.query, p.axqlFilter.host)
		if keys, err := collectAllAXQLSessionKeysFor(ctx, p.axqlConfig(), p.AXQL, req); err == nil {
			keySet := make(map[string]bool, len(keys))
			for _, k := range keys {
				keySet[k] = true
			}
			p.axqlFilter.keys = keySet
			p.axqlFilter.keyOrder = keys
			p.axqlFilter.refreshErr = ""
			p.axqlLastRefresh = time.Now()
			p.axqlCatalogFP = p.axqlPickerFingerprint()
			p.recomputeKeeping(p.cursorRef())
			p.pruneInvisibleMarks()
		} else {
			p.axqlFilter.refreshErr = sanitizeAXQLDisplay(err.Error())
			p.notice = view.ANSI("1;33", "AXQL refresh failed: "+p.axqlFilter.refreshErr)
		}
	}
}
