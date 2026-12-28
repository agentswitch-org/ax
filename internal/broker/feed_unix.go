//go:build darwin || linux

package broker

import (
	"context"
	"io"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode"

	"github.com/agentswitch-org/ax/internal/live"
	"github.com/agentswitch-org/ax/internal/shell"
)

// AgentEvent is a replacement, never a delta. Seq is monotonic across
// extension reloads in one process. Provider diagnostics are codes only.
type AgentEvent struct {
	Source string
	Seq    int64 `json:",string"`
	At     int64 // Unix milliseconds
	Phase  string
	Text   string
	Tool   string
	Error  string
}

type nativeFeed struct {
	source string
	check  sync.Mutex // at most one slow native identity lookup, never held by input
	mu     sync.Mutex // pending replacement only; no I/O
	id     string
	last   AgentEvent
	codex  codexFeed
}

func feedDisabled(env []string) bool {
	for _, kv := range slices.Backward(env) {
		if v, ok := strings.CutPrefix(kv, "AX_AGENT_FEED="); ok {
			return v == "0"
		}
	}
	return os.Getenv("AX_AGENT_FEED") == "0"
}

func (f *nativeFeed) prepare(spec Spec, run, path string) []string {
	var extra []string
	if !feedDisabled(spec.Env) {
		switch spec.Format {
		case "omp", "pi", "opencode", "claude":
			f.source = spec.Format
			extra = []string{"AX_MANAGED_RUN_ID=" + run, "AX_AGENT_FEED_SOCKET=" + path, "AX_AGENT_FEED_SOURCE=" + spec.Format}
		}
	}
	// Keep a user's opt-out for nested AX launches, never an inherited route.
	return shell.MergeEnv(spec.Env, extra, "AX_MANAGED_RUN_ID", "AX_AGENT_FEED_SOCKET", "AX_AGENT_FEED_SOURCE", "AX_AGENT_FEED_PID", "OSC7577_TOKEN")
}

var toolName = regexp.MustCompile(`^[a-zA-Z0-9_.:/-]{1,128}$`)

func (e AgentEvent) valid() bool {
	if e.Seq <= 0 || len(e.Text) > 16384 || e.Phase != "error" && e.Error != "" || e.Phase != "tool" && e.Tool != "" {
		return false
	}
	for _, r := range e.Text {
		if unicode.IsControl(r) && r != '\n' && r != '\t' {
			return false
		}
	}
	switch e.Phase {
	case "working":
		return true
	case "idle", "waiting":
		return e.Text == ""
	case "tool":
		return toolName.MatchString(e.Tool) && e.Text == ""
	case "error":
		switch e.Error {
		case "auth", "quota", "rate", "context", "network", "overload", "provider":
			return e.Text == ""
		}
	}
	return false
}

func (s *supervisor) publisher(pid int, e *AgentEvent) bool {
	if e == nil || e.Source != s.feed.source || !e.valid() {
		return false
	}
	owner := s.info.PID
	switch e.Source {
	case "claude":
		// Hook commands run as a separate process. Never trust inherited
		// credentials from another harness, tool, or nested agent.
		if e.Text != "" || e.Tool != "" || e.Error != "" || parentOf(pid) != owner {
			return false
		}
		exe, argv, err := live.ProcessImage(pid)
		if err != nil {
			return false
		}
		return len(argv) == 3 && argv[1] == "hookstate" && exe != "" && exe == live.ProcessExePath(os.Getpid())
	case "opencode":
		// Match the same npm wrapper exception as resolveIdentity.
		switch filepath.Base(live.ProcessExePath(owner)) {
		case "node", "nodejs":
			return foregroundChild(owner) == pid && filepath.Base(live.ProcessExePath(pid)) == "opencode"
		}
	}
	return pid == owner
}

// Accept one pending replacement from the authenticated native process.
// Even the last provider error survives concurrent input or a stalled store.
// Only release it to a reader after fresh, independent native verification.
// Do not call observe: it holds the control lock and changes Session claims.
func (s *supervisor) handleFeed(c *net.UnixConn, pid int, req request) {
	f := &s.feed
	info := s.info
	if f.source == "" || req.RunID != info.RunID || req.ID == "" || len(req.ID) > 132 {
		return
	}
	if req.Op == "publish" {
		e := req.Event
		if !s.publisher(pid, e) {
			return
		}
		age := time.Since(time.UnixMilli(e.At))
		accepted := false
		f.mu.Lock()
		if e.Seq > f.last.Seq && age >= -time.Second && age < 5*time.Second {
			f.id, f.last = req.ID, *e
			accepted = true
		}
		f.mu.Unlock()
		if accepted && c != nil && e.Source == "claude" {
			_ = writeFrame(c, nil)
		}
		return
	}
	f.mu.Lock()
	e, id := f.last, f.id
	f.mu.Unlock()
	if id != req.ID || time.Since(time.UnixMilli(e.At)) >= 30*time.Second || !f.check.TryLock() {
		return
	}
	current, state := resolveIdentityWith(s.spec, info.PID, s.leaderExe(), &s.idCfg)
	f.check.Unlock()
	if state != identityVerified || current != id {
		return
	}
	select {
	case <-s.exited:
		return
	default:
	}
	info.ID = id
	if writeMessage(c, result(info, nil)) == nil {
		_ = writeMessage(c, e)
	}
}

// ReadAgentEvent addresses just one generation, including when the hook is
// disabled or the peer predates feed support. No inventory scan or disk cache.
func ReadAgentEvent(id, run string) (AgentEvent, bool) {
	dir, err := runtimeDir(false)
	if err != nil {
		return AgentEvent{}, false
	}
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	c, info, err := connect(ctx, dir, request{Op: "feed", ID: id, RunID: run})
	if err != nil {
		return AgentEvent{}, false
	}
	defer c.Close()
	deadline, _ := ctx.Deadline()
	_ = c.SetReadDeadline(deadline)
	var e AgentEvent
	if readMessage(c, &e) != nil || e.Source != info.Format || !e.valid() {
		return AgentEvent{}, false
	}
	return e, true
}

const claudeHookTimeout = 40 * time.Millisecond

// PublishClaudeHook sends one local publish asynchronously before hookstate
// performs its normal work so socket backpressure never delays the hook. The
// returned cleanup waits up to one short overall deadline for the supervisor
// to authenticate and acknowledge or close the stream, keeping the socket and
// process alive across Darwin LOCAL_PEERPID and kern.procargs2 checks while
// remaining compatible with older EOF-only supervisors.
func PublishClaudeHook(id, phase string) func() {
	if os.Getenv("AX_AGENT_FEED_SOURCE") != "claude" || id == "" || len(id) > 128 || os.Getenv("AX_AGENT_FEED_PID") != strconv.Itoa(os.Getppid()) {
		return nil
	}
	run, path := os.Getenv("AX_MANAGED_RUN_ID"), os.Getenv("AX_AGENT_FEED_SOCKET")
	if !validRun(run) || filepath.Base(path) != run+".sock" {
		return nil
	}
	return publishClaudeHook(path, run, id, phase, claudeHookTimeout)
}

func publishClaudeHook(path, run, id, phase string, timeout time.Duration) func() {
	st, err := os.Lstat(path)
	if err != nil || st.Mode()&os.ModeSocket == 0 || int(st.Sys().(*syscall.Stat_t).Uid) != os.Geteuid() {
		return nil
	}
	now := time.Now()
	deadline := now.Add(timeout)
	done := make(chan struct{})
	go func() {
		defer close(done)
		raw, err := (&net.Dialer{Deadline: deadline}).Dial("unix", path)
		if err != nil {
			return
		}
		c := raw.(*net.UnixConn)
		defer c.Close()
		if peerPID(c) <= 0 {
			return
		}
		_ = c.SetDeadline(deadline)
		e := &AgentEvent{Source: "claude", Seq: now.UnixNano(), At: now.UnixMilli(), Phase: phase}
		if writeMessage(c, request{Op: "publish", ID: id, RunID: run, Event: e}) != nil {
			return
		}
		var ack [4]byte
		_, _ = io.ReadFull(c, ack[:])
	}()
	var once sync.Once
	return func() {
		once.Do(func() { <-done })
	}
}
