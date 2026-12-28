//go:build darwin || linux

package broker

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"io"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/agentswitch-org/ax/internal/axdir"
	"golang.org/x/sys/unix"
)

type codexStore struct {
	pattern string
	idRe    *regexp.Regexp
	idIdx   int
	literal bool
}

// codexFeed caches incremental rollout parsing per supervisor across viewers,
// avoiding full store indexing or repeated reads of unchanged rollout bytes.
type codexFeed struct {
	mu            sync.Mutex
	id            string
	storesLoaded  bool
	stores        []codexStore
	path          string
	info          os.FileInfo
	offset        int64
	head          [128]byte
	headLen       int
	discardLine   bool
	identityKnown bool
	identityMatch bool
	phase         string
	at            time.Time
	inputCalls    map[string]bool
	scans         int // read passes, for deterministic tests
}

func (c *codexFeed) resetFile() {
	c.info = nil
	c.offset = 0
	c.headLen = 0
	c.discardLine = false
	c.identityKnown = false
	c.identityMatch = false
	c.phase = ""
	c.at = time.Time{}
	c.inputCalls = nil
}

func (c *codexFeed) record(phase string, at time.Time) {
	if !at.IsZero() && !at.Before(c.at) {
		c.phase, c.at = phase, at
	}
}

func parseCodexTime(raw string) time.Time {
	t, _ := time.Parse(time.RFC3339Nano, raw)
	return t
}

func (c *codexFeed) consumeLine(line []byte, id string) {
	if !bytes.Contains(line, []byte("event_msg")) &&
		!bytes.Contains(line, []byte("request_user_input")) &&
		!bytes.Contains(line, []byte("session_meta")) &&
		(len(c.inputCalls) == 0 || !bytes.Contains(line, []byte("function_call_output"))) {
		return
	}
	var rec struct {
		Timestamp string `json:"timestamp"`
		Type      string `json:"type"`
		Payload   struct {
			ID       string `json:"id"`
			ThreadID string `json:"thread_id"`
			Type     string `json:"type"`
			Name     string `json:"name"`
			CallID   string `json:"call_id"`
		} `json:"payload"`
	}
	if json.Unmarshal(line, &rec) != nil {
		return
	}
	switch rec.Type {
	case "session_meta":
		if rec.Payload.ID != "" {
			if !c.identityKnown {
				c.identityKnown = true
				c.identityMatch = rec.Payload.ID == id
			} else if rec.Payload.ID != id {
				c.identityMatch = false
			}
		}
	case "event_msg":
		if rec.Payload.ThreadID != "" && rec.Payload.ThreadID != id {
			return
		}
		at := parseCodexTime(rec.Timestamp)
		if at.IsZero() {
			return
		}
		switch rec.Payload.Type {
		case "task_started":
			clear(c.inputCalls)
			c.record("working", at)
		case "task_complete", "turn_aborted":
			clear(c.inputCalls)
			c.record("idle", at)
		case "error", "turn_failed", "task_failed":
			clear(c.inputCalls)
			c.record("error", at)
		}
	case "response_item":
		at := parseCodexTime(rec.Timestamp)
		if at.IsZero() {
			return
		}
		switch {
		case rec.Payload.Type == "function_call" && rec.Payload.Name == "request_user_input" && rec.Payload.CallID != "":
			if c.inputCalls == nil {
				c.inputCalls = map[string]bool{}
			}
			c.inputCalls[rec.Payload.CallID] = true
			c.record("waiting", at)
		case rec.Payload.Type == "function_call_output" && c.inputCalls[rec.Payload.CallID]:
			delete(c.inputCalls, rec.Payload.CallID)
			if len(c.inputCalls) == 0 {
				c.record("working", at)
			}
		}
	}
}

func codexRolloutGlobs(glob, id string) (patterns []string, literal bool) {
	if glob == "" || id == "" || strings.ContainsAny(id, "*?[]/\\") || axdir.ValidateSessionID(id) != nil {
		return nil, false
	}
	slash := filepath.ToSlash(glob)
	switch {
	case strings.HasSuffix(slash, "/rollout-*.jsonl"):
		return []string{filepath.FromSlash(strings.TrimSuffix(slash, "rollout-*.jsonl") + "rollout-*-" + id + ".jsonl")}, false
	case strings.HasSuffix(slash, "/*.jsonl"):
		dir := strings.TrimSuffix(slash, "*.jsonl")
		return []string{
			filepath.FromSlash(dir + id + ".jsonl"),
			filepath.FromSlash(dir + "rollout-*-" + id + ".jsonl"),
		}, false
	case !strings.ContainsAny(glob, "*?["):
		return []string{glob}, true
	default:
		return nil, false
	}
}

func codexStores(spec Spec, id string, cfgCache *identityConfigCache) []codexStore {
	if id == "" || strings.ContainsAny(id, "*?[]/\\") || axdir.ValidateSessionID(id) != nil {
		return nil
	}
	if spec.Harness == "" {
		spec.Harness = "codex"
	}
	h := identityHarness(spec, "codex", cfgCache)
	var idRe *regexp.Regexp
	idIdx := -1
	if h.IDRe != "" {
		if compiled, err := regexp.Compile(h.IDRe); err == nil {
			if idx := compiled.SubexpIndex("id"); idx >= 0 {
				idRe, idIdx = compiled, idx
			}
		}
	}
	var stores []codexStore
	for _, st := range h.Stores {
		patterns, literal := codexRolloutGlobs(st.Glob, id)
		for _, pattern := range patterns {
			stores = append(stores, codexStore{pattern: pattern, idRe: idRe, idIdx: idIdx, literal: literal})
		}
	}
	return stores
}

func matchExactCodexPath(match, id string, st codexStore) bool {
	if st.literal {
		return true
	}
	base := filepath.Base(match)
	if base == id+".jsonl" {
		return true
	}
	if !strings.HasPrefix(base, "rollout-") || !strings.HasSuffix(base, "-"+id+".jsonl") {
		return false
	}
	if st.idRe != nil {
		m := st.idRe.FindStringSubmatch(filepath.ToSlash(match))
		return m != nil && m[st.idIdx] == id
	}
	return true
}

func findCodexRollout(stores []codexStore, id string) string {
	var best string
	var bestMod time.Time
	for _, st := range stores {
		matches, err := filepath.Glob(st.pattern)
		if err != nil {
			continue
		}
		for _, match := range matches {
			if !matchExactCodexPath(match, id, st) {
				continue
			}
			fi, err := os.Lstat(match)
			if err != nil || !fi.Mode().IsRegular() {
				continue
			}
			if best == "" || fi.ModTime().After(bestMod) {
				best, bestMod = match, fi.ModTime()
			}
		}
	}
	return best
}

func (s *supervisor) codexPhase(id string) (string, time.Time) {
	c := &s.feed.codex
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.id != id {
		c.id = id
		c.storesLoaded = false
		c.stores = nil
		c.path = ""
		c.resetFile()
	}
	if !c.storesLoaded {
		c.stores = codexStores(s.spec, id, &s.idCfg)
		c.storesLoaded = true
	}
	if len(c.stores) == 0 {
		return "", time.Time{}
	}
	if c.path == "" {
		c.path = findCodexRollout(c.stores, id)
	}
	var st os.FileInfo
	for range 2 {
		if c.path == "" {
			return "", time.Time{}
		}
		var err error
		st, err = os.Lstat(c.path)
		if err == nil && st.Mode().IsRegular() {
			break
		}
		c.path = findCodexRollout(c.stores, id)
		c.resetFile()
		st = nil
	}
	if st == nil {
		c.path = ""
		return "", time.Time{}
	}
	if c.info != nil && os.SameFile(c.info, st) && st.Size() == c.info.Size() && st.ModTime().Equal(c.info.ModTime()) {
		if !c.identityKnown || !c.identityMatch {
			return "", time.Time{}
		}
		return c.phase, c.at
	}
	f, err := os.OpenFile(c.path, os.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
	if err != nil {
		return "", time.Time{}
	}
	defer f.Close()
	st, err = f.Stat()
	if err != nil || !st.Mode().IsRegular() {
		return "", time.Time{}
	}
	needReset := c.info == nil ||
		!os.SameFile(c.info, st) ||
		st.Size() < c.offset ||
		st.Size() < c.info.Size() ||
		(st.Size() == c.info.Size() && !st.ModTime().Equal(c.info.ModTime()))
	if !needReset && c.headLen > 0 {
		var head [128]byte
		n, rErr := f.ReadAt(head[:c.headLen], 0)
		if (rErr != nil && rErr != io.EOF) || n != c.headLen || !bytes.Equal(head[:n], c.head[:c.headLen]) {
			needReset = true
		}
	}
	if needReset {
		c.resetFile()
	} else if c.identityKnown && !c.identityMatch {
		c.info = st
		return "", time.Time{}
	}
	c.info = st
	wantHead := int(min(st.Size(), int64(len(c.head))))
	if c.headLen < wantHead {
		if n, rErr := f.ReadAt(c.head[:wantHead], 0); rErr == nil || rErr == io.EOF {
			c.headLen = n
		}
	}
	if st.Size() > c.offset {
		const maxLine = 2 << 20
		c.scans++
		r := bufio.NewReaderSize(io.NewSectionReader(f, c.offset, st.Size()-c.offset), 64<<10)
		var buf []byte
		var lineBytes int64
		for {
			chunk, err := r.ReadSlice('\n')
			lineBytes += int64(len(chunk))
			if err == bufio.ErrBufferFull {
				if !c.discardLine {
					if len(buf)+len(chunk) <= maxLine {
						buf = append(buf, chunk...)
					} else {
						buf = nil
						c.discardLine = true
						c.offset += lineBytes
						lineBytes = 0
					}
				} else {
					c.offset += lineBytes
					lineBytes = 0
				}
				continue
			}
			if err != nil {
				if err != io.EOF {
					return "", time.Time{}
				}
				if c.discardLine {
					c.offset += lineBytes
				} else if len(buf)+len(chunk) > maxLine {
					c.discardLine = true
					c.offset += lineBytes
				}
				break // retry incomplete <=maxLine trailing record after next append
			}
			if c.discardLine {
				c.discardLine = false
			} else if len(buf)+len(chunk) <= maxLine {
				line := chunk
				if len(buf) > 0 {
					line = append(buf, chunk...)
				}
				c.consumeLine(line, id)
			}
			c.offset += lineBytes
			buf = buf[:0]
			lineBytes = 0
		}
	}
	if !c.identityKnown || !c.identityMatch {
		return "", time.Time{}
	}
	return c.phase, c.at
}

// A separate probe keeps native identity I/O off the PTY input path. A
// provisional launch ID is enough to display the harness during startup,
// but never enough to tell a terminal how to restore it.
func (s *supervisor) handleProgram(c *net.UnixConn, pid int, req request) {
	info := s.info
	if req.RunID != info.RunID || req.ID == "" || !terminalPID(pid) {
		return
	}
	// A slow native store must not accumulate unbounded probes or
	// invalidate the proof of a different viewer of this same run.
	s.display.Lock()
	var current *viewer
	for _, v := range s.display.viewers {
		if v.pid == pid && v.id == req.ID && v.probe.TryLock() {
			current = v
			break
		}
	}
	s.display.Unlock()
	if current == nil {
		return
	}
	defer current.probe.Unlock()
	id, state := resolveIdentityWith(s.spec, info.PID, s.leaderExe(), &s.idCfg)
	if state != identityVerified || id != req.ID {
		return
	}
	phase := s.programPhase(id)
	s.control.Lock()
	owned := s.routed == id && s.claimed == id
	s.control.Unlock()
	if !owned {
		return
	}
	select {
	case <-s.exited:
		return
	case <-current.done:
		return
	default:
	}
	info.ID = id
	if writeMessage(c, result(info, nil)) == nil {
		_ = writeMessage(c, phase)
	}
}

// Only lifecycle signals from this run count. Never default to idle without
// an observed signal, derive activity from rendered text, or forward tool
// names, prompts or diagnostics.
func (s *supervisor) programPhase(id string) string {
	if axdir.ValidateSessionID(id) != nil {
		return ""
	}
	started := s.info.Started
	phase, at := "", started
	floor := started.Truncate(time.Millisecond)
	s.feed.mu.Lock()
	// The native feed publishes changes, not heartbeats. Unlike a Web
	// snapshot, the last phase stays current while handleProgram keeps
	// verifying the same owner. A conflicting signal isn't proof of idle.
	if s.feed.id != "" && s.feed.last.At > 0 {
		if stamp := time.UnixMilli(s.feed.last.At); s.feed.id == id && !stamp.Before(floor) && programStates[s.feed.last.Phase] != "" {
			phase = s.feed.last.Phase
			if stamp.After(at) {
				at = stamp
			}
		}
	}
	s.feed.mu.Unlock()
	if cmp.Or(s.spec.Format, s.spec.Harness) == "codex" {
		if cPhase, cAt := s.codexPhase(id); programStates[cPhase] != "" && !cAt.IsZero() && !cAt.Before(floor) && (phase == "" || !cAt.Before(at)) {
			phase = cPhase
			if cAt.After(at) {
				at = cAt
			}
		}
	}
	path := axdir.StatePath("hookstate", id)
	f, err := os.OpenFile(path, os.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
	if err != nil {
		return phase
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil || !st.Mode().IsRegular() || !st.ModTime().After(at) || st.Size() > 32 {
		return phase
	}
	var buf [32]byte
	if _, err := io.ReadFull(f, buf[:st.Size()]); err == nil {
		if hook := strings.TrimSpace(string(buf[:st.Size()])); programStates[hook] != "" {
			return hook
		}
	}
	return phase
}

func (p *viewerProgram) probe(ctx context.Context) (string, bool) {
	state, _, ok := p.probeInfo(ctx)
	return state, ok
}

func (p *viewerProgram) probeInfo(ctx context.Context) (string, string, bool) {
	dir, err := runtimeDir(false)
	if err != nil {
		return "", "", false
	}
	ctx, cancel := context.WithTimeout(ctx, 750*time.Millisecond)
	defer cancel()
	c, info, err := connect(ctx, dir, request{Op: "program", ID: p.id, RunID: p.run})
	if err != nil {
		return "", "", false
	}
	defer c.Close()
	deadline, _ := ctx.Deadline()
	_ = c.SetReadDeadline(deadline)
	var phase string
	if readMessage(c, &phase) != nil || !terminalPID(os.Getpid()) {
		return "", "", false
	}
	if len(os.Args) >= 2 && os.Args[1] == "__ax_run" && (len(os.Args) < 7 || info.LaunchKey == "" || os.Args[2] != info.LaunchKey || os.Args[3] != info.ID || os.Args[4] != info.Harness || os.Args[5] != info.Format) {
		return "", "", false
	}
	return programStates[phase], programAppKey(info.Harness, info.Format), true
}
