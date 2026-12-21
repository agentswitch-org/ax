package live

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/shell"
	"github.com/google/uuid"
)

var grokVersionedBinary = regexp.MustCompile(`^grok-[0-9]+(\.[0-9]+)+-(macos|linux|windows)-(aarch64|arm64|x86_64|amd64)(\.exe)?$`)

// IsGrokBinary reports whether name is a Grok executable (plain or versioned).
func IsGrokBinary(name string) bool {
	base := filepath.Base(name)
	trimmed := strings.TrimSuffix(base, ".exe")
	return strings.EqualFold(trimmed, "grok") || grokVersionedBinary.MatchString(base)
}

func matchesHarnessBinary(argv0, format string) (string, bool) {
	base := filepath.Base(argv0)
	trimmed := strings.TrimSuffix(base, ".exe")
	switch format {
	case "antigravity":
		return "agy", strings.EqualFold(trimmed, "agy")
	case "codex", "claude", "opencode":
		return format, strings.EqualFold(trimmed, format)
	case "grok":
		return "grok", IsGrokBinary(base)
	default:
		return "", false
	}
}

// Claude records the current (not necessarily launched) conversation for
// each interactive client. Ignore stale PID files from a previous process.
func ClaudeSession(h config.Harness, pid int, birth time.Time) string {
	if h.Format != "claude" || pid <= 0 || birth.IsZero() {
		return ""
	}
	var found string
	for _, st := range h.EffectiveStores() {
		root, ok := config.StoreRoot("claude", st)
		if !ok || st.Xlate != "" {
			continue
		}
		f, err := os.Open(filepath.Join(root, "sessions", strconv.Itoa(pid)+".json"))
		if err != nil {
			continue
		}
		b, err := io.ReadAll(io.LimitReader(f, 65537))
		f.Close()
		var r struct {
			PID       int
			SessionID string
			StartedAt int64
		}
		if err != nil || len(b) > 65536 || json.Unmarshal(b, &r) != nil || r.PID != pid || len(r.SessionID) != 36 || uuid.Validate(r.SessionID) != nil || r.StartedAt < birth.UnixMilli() || r.StartedAt > birth.Add(time.Minute).UnixMilli() {
			continue
		}
		if found != "" && found != r.SessionID {
			return ""
		}
		found = r.SessionID
	}
	return found
}

// ClaudeSessionOpen checks native clients even when no mux Target is visible.
func ClaudeSessionOpen(h config.Harness, id string) bool {
	for _, st := range h.EffectiveStores() {
		root, ok := config.StoreRoot("claude", st)
		if !ok || st.Xlate != "" {
			continue
		}
		files, _ := os.ReadDir(filepath.Join(root, "sessions"))
		for _, file := range files {
			name, ok := strings.CutSuffix(file.Name(), ".json")
			if !ok || file.IsDir() {
				continue
			}
			pid, err := strconv.Atoi(name)
			if err == nil && pid > 0 && ClaudeSession(h, pid, ProcessStartedAt(pid)) == id {
				return true
			}
		}
	}
	return false
}

// PermissionOwner never registers an adopted launch or makes it killable by
// AX's generic stop action. A foreign process needs independent native proof
// of both this conversation and its birth, not a pane tag or matching cwd.
func PermissionOwner(h config.Harness, id string, pid int) Entry {
	if pid <= 0 {
		return Entry{}
	}
	recorded := Snapshot()[id]
	recordedMatchesPID := Running(recorded) && (recorded.PID == pid || IsAncestorPID(recorded.PID, pid))
	if Running(recorded) && !recordedMatchesPID {
		return Entry{}
	}
	birth := ProcessStartedAt(pid)
	start := processStartToken(pid)
	if start == "" || birth.IsZero() {
		return Entry{}
	}
	var owner string
	switch h.Format {
	case "codex":
		owner = CodexOwnedSession(h, pid)
		if owner == "" && recordedMatchesPID && codexArgvResumesID(processArgv(pid), id) {
			owner = id
		}
	case "grok":
		owners := ReadGrokOwners([]config.Harness{h})
		owner = owners.SessionFor(pid, birth.UnixMicro())
		for _, o := range owners {
			if o.ID == id && o.PID > 0 && o.PID != pid && o.Start > 0 && ProcessStartedAt(o.PID).UnixMicro() == o.Start {
				return Entry{}
			}
		}
	case "antigravity":
		owner = AntigravitySession([]config.Harness{h}, pid)
	case "claude":
		owner = ClaudeSession(h, pid, birth)
		if owner == "" && Running(recorded) {
			return recorded
		}
	case "opencode":
		active, observed := OpenCodeRoute(pid)
		if observed {
			owner = active
		} else if Running(recorded) {
			return recorded
		}
	default:
		if Running(recorded) {
			return recorded
		}
		return Entry{}
	}
	if owner != id || owner == "" {
		return Entry{}
	}
	if Running(recorded) && recorded.PID == pid {
		return recorded
	}
	argv := processArgv(pid)
	if len(argv) == 0 {
		return Entry{}
	}
	binary, ok := matchesHarnessBinary(argv[0], h.Format)
	if !ok {
		return Entry{}
	}
	cmd := shell.Invoke(binary)
	for _, arg := range argv[1:] {
		cmd += " " + shell.Quote(arg)
	}
	e := Entry{PID: pid, StartToken: directPrefix + start, Cmd: cmd}
	if !Running(e) {
		return Entry{}
	}
	return e
}

func ProcessArgv(pid int) []string {
	return processArgv(pid)
}

func ProcessExePath(pid int) string {
	return processExePath(pid)
}

// ForegroundPermissionArgs is for displaying launch evidence only; it does
// not establish the conversation's identity or authorize a restart.
func ForegroundPermissionArgs(pid int, format string) []string {
	argv := processArgv(pid)
	if len(argv) == 0 {
		return nil
	}
	if _, ok := matchesHarnessBinary(argv[0], format); !ok {
		return nil
	}
	return argv
}

func nulArgs(b []byte, n int) []string {
	var args []string
	for len(b) > 0 && n != 0 {
		i := bytes.IndexByte(b, 0)
		if i < 0 {
			if n < 0 {
				args = append(args, string(b))
				return args
			}
			return nil
		}
		args = append(args, string(b[:i]))
		b = b[i+1:]
		n--
	}
	if n > 0 {
		return nil
	}
	return args
}

func StopPermissionOwner(h config.Harness, id string, expected Entry) error {
	if !Running(expected) || PermissionOwner(h, id, expected.PID) != expected {
		return errors.New("Session owner changed; nothing stopped")
	}
	return terminate(expected.PID)
}

func ForceStopPermissionOwner(h config.Harness, id string, expected Entry) error {
	if !Running(expected) || PermissionOwner(h, id, expected.PID) != expected {
		return errors.New("Session owner changed; nothing stopped")
	}
	return terminateForce(expected.PID)
}

func codexArgvResumesID(argv []string, id string) bool {
	if len(argv) < 3 || uuid.Validate(id) != nil {
		return false
	}
	if _, ok := matchesHarnessBinary(argv[0], "codex"); !ok {
		return false
	}
	for i := 1; i+1 < len(argv); i++ {
		if argv[i] == "--" {
			break
		}
		if argv[i] == "resume" && argv[i+1] == id {
			return true
		}
	}
	return false
}
