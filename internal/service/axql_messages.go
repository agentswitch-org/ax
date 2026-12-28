package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/agentswitch-org/ax/internal/adopt"
	"github.com/agentswitch-org/ax/internal/axdir"
	"github.com/agentswitch-org/ax/internal/axql"
	"github.com/agentswitch-org/ax/internal/messageindex"
	"github.com/agentswitch-org/ax/internal/session"
)

const (
	// MaxAXQLMaterializedMessages and MaxAXQLMaterializedMessageBytes bound
	// rows concurrently held by message cursors, not the history they visit.
	MaxAXQLMaterializedMessages     = 50000
	MaxAXQLMaterializedMessageBytes = 64 << 20
)

// AXQLMessageKey derives the immutable canonical message key for a local
// conversational turn so replacement or truncation cannot silently redirect a
// message key. Late sender evidence does not change identity.
func AXQLMessageKey(sessionKey string, m messageindex.Message) string {
	h := sha256.New()
	h.Write([]byte("ax-axql-msg-v2\x00"))
	writeHashStr(h, sessionKey)
	writeHashU64(h, uint64(m.Seq))
	writeHashU64(h, uint64(m.Timestamp.UnixNano()))
	writeHashStr(h, m.Role)
	writeHashStr(h, m.Content)
	sum := h.Sum(nil)
	return "msg:" + hex.EncodeToString(sum[:16])
}

// filterAuthorizedLocalTranscriptSessions retains only true local saved
// Session histories suitable for local transcript indexing. Remote Sessions,
// non-agent panes, native pane placeholders, observed-only projections,
// invalid IDs, and ambiguous duplicate local IDs are strictly excluded.
func filterAuthorizedLocalTranscriptSessions(sessions []session.Session) []session.Session {
	if len(sessions) == 0 {
		return nil
	}
	ambiguous := make(map[string]bool)
	byID := make(map[string]session.Session, len(sessions))
	for _, sess := range sessions {
		if sess.Host != "" || sess.NonAgent || adopt.IsNonAgentID(sess.ID) || adopt.IsNativeID(sess.ID) {
			continue
		}
		if sess.LivePane != "" || sess.ObservedOnly {
			continue
		}
		if sess.ID == "" || axdir.ValidateSessionID(sess.ID) != nil || localKey(sess.ID) != nil {
			continue
		}
		if sess.AmbiguousHistory {
			ambiguous[sess.ID] = true
			continue
		}
		format := session.FormatForSession(sess)
		hasStore := false
		switch {
		case format == "opencode":
			hasStore = sess.Database != ""
		case strings.HasPrefix(format, "adapter:"):
			hasStore = strings.TrimPrefix(format, "adapter:") != ""
		default:
			hasStore = sess.File != ""
		}
		if !hasStore {
			continue
		}
		if prev, exists := byID[sess.ID]; exists {
			if prev.File != sess.File || prev.Database != sess.Database || prev.Format != sess.Format || prev.Isolated != sess.Isolated {
				ambiguous[sess.ID] = true
			}
			continue
		}
		byID[sess.ID] = sess
	}
	out := make([]session.Session, 0, len(byID))
	for id, sess := range byID {
		if ambiguous[id] {
			continue
		}
		out = append(out, sess)
	}
	slices.SortFunc(out, func(a, b session.Session) int {
		return strings.Compare(a.ID, b.ID)
	})
	return out
}

type axqlSessionLatest struct {
	hasUser      bool
	userMsg      string
	userTS       time.Time
	userOrigin   string
	userSenderID string

	hasAssistant bool
	assistantMsg string
	assistantTS  time.Time
}

func collectLocalSessionLatest(ctx context.Context, index *messageindex.Snapshot) (map[string]*axqlSessionLatest, error) {
	out := make(map[string]*axqlSessionLatest)
	err := index.Scan(ctx, messageindex.Options{LatestOnly: true}, func(m messageindex.Message) error {
		rec := out[m.SessionID]
		if rec == nil {
			rec = &axqlSessionLatest{}
			out[m.SessionID] = rec
		}
		// session_latest already selects one nonempty turn per role by
		// timestamp and sequence, independently of message cursor filters.
		switch m.Role {
		case "user":
			rec.hasUser = true
			rec.userMsg, rec.userTS = m.Content, m.Timestamp
			rec.userOrigin, rec.userSenderID = m.Origin, m.SenderSessionID
		case "assistant":
			rec.hasAssistant = true
			rec.assistantMsg, rec.assistantTS = m.Content, m.Timestamp
		}
		return nil
	})
	return out, err
}

func formatAXQLByteLimit(n int) string {
	const mib = 1 << 20
	if n >= mib && n%mib == 0 {
		return fmt.Sprintf("%d MiB (%d bytes)", n/mib, n)
	}
	return fmt.Sprintf("%d bytes", n)
}

func applySessionActivityTranscriptFields(row axql.Row, latest *axqlSessionLatest, host string) {
	if latest == nil {
		return
	}
	if latest.hasUser {
		setOptString(row, axql.SessionActivityFieldLastUserMessage, latest.userMsg)
		setOptTime(row, axql.SessionActivityFieldLastUserTimestamp, latest.userTS)
		setOptString(row, axql.SessionActivityFieldLastUserOrigin, latest.userOrigin)
		setOptString(row, axql.SessionActivityFieldLastUserSenderSessionID, axql.SessionReference(host, latest.userSenderID))
	}
	if latest.hasAssistant {
		setOptString(row, axql.SessionActivityFieldLastAssistantMessage, latest.assistantMsg)
		setOptTime(row, axql.SessionActivityFieldLastAssistantTimestamp, latest.assistantTS)
	}
}

type axqlMessageOwner struct {
	key, harness string
}

type axqlMessageSource struct {
	index *messageindex.Snapshot
	host  string
	meta  map[string]axqlMessageOwner

	// A cursor may be suspended in emit while SQLite probes another cursor.
	// Never hold the lock across emit, or a self-join would deadlock.
	mu                sync.Mutex
	rows, bytes       int
	maxRows, maxBytes int
}

func newAXQLMessageSource(index *messageindex.Snapshot, history []session.Session, host string) *axqlMessageSource {
	src := &axqlMessageSource{
		index:    index,
		host:     host,
		meta:     make(map[string]axqlMessageOwner, len(history)),
		maxRows:  MaxAXQLMaterializedMessages,
		maxBytes: MaxAXQLMaterializedMessageBytes,
	}
	for _, sess := range history {
		key := axql.SessionReference(host, sess.ID)
		src.meta[sess.ID] = axqlMessageOwner{key, sess.Harness}
	}
	return src
}

// Constraints are necessary conditions supplied by SQLite, never a source of
// authorization. Keep strict bounds inclusive to avoid overflow at either end;
// SQLite always rechecks the original predicate, including NULL semantics.
func messageIndexOptions(host string, constraints []axql.MessageConstraint) messageindex.Options {
	var opts messageindex.Options
	for _, c := range constraints {
		lower := c.Op == "=" || c.Op == ">" || c.Op == ">="
		upper := c.Op == "=" || c.Op == "<" || c.Op == "<="
		switch v := c.Value.(type) {
		case string:
			if c.Field == axql.MessageFieldContent && (c.Op == "=" || c.Op == "contains") {
				if len(v) > len(opts.Contains) {
					opts.Contains = v
				}
			} else if c.Op == "=" {
				switch c.Field {
				case axql.MessageFieldSessionID:
					if host == "" {
						opts.SessionID = v
					} else if id, ok := strings.CutPrefix(v, host+"/"); ok {
						opts.SessionID = id
					}
				case axql.MessageFieldRole:
					opts.Role = v
				}
			}
		case int64:
			if c.Field != axql.MessageFieldSeq {
				continue
			}
			if lower && (opts.MinSeq == nil || v > *opts.MinSeq) {
				opts.MinSeq = &v
			}
			if upper && (opts.MaxSeq == nil || v < *opts.MaxSeq) {
				opts.MaxSeq = &v
			}
		case time.Time:
			if c.Field != axql.MessageFieldTimestamp {
				continue
			}
			if lower && (opts.MinTime == nil || v.After(*opts.MinTime)) {
				opts.MinTime = &v
			}
			if upper && (opts.MaxTime == nil || v.Before(*opts.MaxTime)) {
				opts.MaxTime = &v
			}
		}
	}
	return opts
}

func (s *axqlMessageSource) scan(ctx context.Context, constraints []axql.MessageConstraint, emit func(axql.Row) error) error {
	opts := messageIndexOptions(s.host, constraints)
	return s.index.Scan(ctx, opts, func(m messageindex.Message) error {
		info, ok := s.meta[m.SessionID]
		if !ok {
			return nil
		}
		size := 256 + len(m.Content) + len(m.Role) + len(m.Origin) + len(m.SenderSessionID) + len(info.key)
		s.mu.Lock()
		if s.rows >= s.maxRows || size > s.maxBytes-s.bytes {
			s.mu.Unlock()
			return newAXQLError(AXQLErrLimitExceeded, ErrAXQLLimitExceeded,
				fmt.Sprintf("concurrent message cursors exceed the materialization limit (%d rows or %s); query session_activity for latest turns", s.maxRows, formatAXQLByteLimit(s.maxBytes)), nil, nil, nil)
		}
		s.rows++
		s.bytes += size
		s.mu.Unlock()
		row := axql.Row{
			axql.MessageFieldID:        AXQLMessageKey(info.key, m),
			axql.MessageFieldSessionID: info.key,
			axql.MessageFieldHarness:   info.harness,
			axql.MessageFieldSeq:       int64(m.Seq),
			axql.MessageFieldRole:      m.Role,
			axql.MessageFieldContent:   m.Content,
			axql.MessageFieldOrigin:    m.Origin,
		}
		setOptString(row, axql.MessageFieldHost, s.host)
		setOptTime(row, axql.MessageFieldTimestamp, m.Timestamp)
		setOptString(row, axql.MessageFieldSenderSessionID, axql.SessionReference(s.host, m.SenderSessionID))
		err := emit(row)
		s.mu.Lock()
		s.rows--
		s.bytes -= size
		s.mu.Unlock()
		return err
	})
}

func estimateAXQLResultRowsBytes(rows []axql.ResultRow) int {
	total := 1024
	for _, r := range rows {
		total += 128 + len(r.SourceKey) + len(r.SessionKey) + 16*len(r.Values)
		for _, v := range r.Values {
			if s, ok := v.(string); ok {
				total += len(s)
			}
		}
	}
	return total
}
