package live

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/agentswitch-org/ax/internal/config"
	"github.com/google/uuid"
)

// CodexIdentityArgs recognizes ordinary launches and UUID resumes where AX
// can account for the status line. This is intentionally narrower than the
// set of interactive commands: a profile, project override, prompt or unknown
// option cannot be treated as part of the probe. Return the explicit line,
// if any, so launch preparation never replaces one.
func CodexIdentityArgs(argv []string) (line string, ok bool) {
	if len(argv) == 0 {
		return "", false
	}
	resume := false
	for i := 1; i < len(argv); i++ {
		switch argv[i] {
		case "resume":
			i++
			if resume || i == len(argv) || uuid.Validate(argv[i]) != nil {
				return "", false
			}
			resume = true
			continue
		case "--dangerously-bypass-approvals-and-sandbox", "--yolo":
			continue
		}
		flag, value, inline := strings.Cut(argv[i], "=")
		switch flag {
		case "-m", "--model", "-s", "--sandbox", "-a", "--ask-for-approval", "-c", "--config":
		default:
			return "", false
		}
		if !inline {
			i++
			if i == len(argv) {
				return "", false
			}
			value = argv[i]
		}
		if value == "" || strings.HasPrefix(value, "-") {
			return "", false
		}
		if flag == "-c" || flag == "--config" {
			if value == "check_for_update_on_startup=false" {
				continue
			}
			rest, found := strings.CutPrefix(value, "tui.status_line=")
			if !found || rest == "" || line != "" {
				return "", false
			}
			line = rest
		}
	}
	return line, true
}

func supervisedCodex(h config.Harness, pid int, dir string, screen func() string) (string, bool) {
	batch := BatchOpenFiles([]int{pid})
	proc, ok := batch[pid]
	if !ok {
		return "", true
	}
	if !codexCommMatches(h, proc.Comm) {
		return "", false // Child re-exec has not reached Codex yet.
	}
	for _, p := range proc.Files {
		if isCodexOwnerFile(p) {
			// Even a partial or conflicting native writer observation vetoes
			// a shared-server match during a conversation switch.
			id := codexOwnedSessionFromMap(h, pid, batch)
			if id != "" {
				for _, file := range proc.Files {
					if strings.HasSuffix(file, "-"+id+".jsonl") && CodexWriterBusy(h, file, id) {
						return id, true
					}
				}
			}
			return "", true
		}
	}
	if screen == nil {
		return "", false
	}
	return supervisedCodexStatus(h, dir, screen, processArgv(pid))
}

func supervisedCodexStatus(h config.Harness, dir string, screen func() string, argv []string) (string, bool) {
	// A skipped probe can leave a user-defined title in the first slot.
	// Even the UUID of a loaded sibling thread is not an identity then.
	line, ok := CodexIdentityArgs(argv)
	var items []string
	if !ok || line == "" || json.Unmarshal([]byte(line), &items) != nil || len(items) == 0 || items[0] != "thread-id" {
		return "", false
	}
	id := codexStatusID(screen())
	if id == "" {
		return "", false
	}
	// A shared-server TUI has no writer descriptors. Require the explicit
	// status item, a fresh local daemon read and an unchanged visible ID.
	if !loadedCodexID(h, id, dir) || codexStatusID(screen()) != id {
		return "", true
	}
	return id, true
}

// Read only a standalone UUID status item beneath Codex's composer, never
// a title, a draft, a transcript line or a UUID on a covered footer.
func codexStatusID(screen string) string {
	lines := strings.Split(strings.TrimSpace(screen), "\n")
	end := len(lines) - 1
	if end < 2 {
		return ""
	}
	last, _, _ := strings.Cut(strings.TrimSpace(lines[end]), "  ")
	if last == "? for shortcuts" || last == "← for agents · ? for shortcuts" {
		end--
	} else if rule := strings.TrimSpace(lines[end-1]); len(rule) < 9 || strings.Trim(rule, "─") != "" {
		return ""
	}
	for i := end - 1; i >= max(0, end-6); i-- {
		line := strings.TrimSpace(lines[i])
		if line == "" || strings.Trim(line, "─") == "" {
			continue
		}
		if !strings.HasPrefix(line, "›") {
			return ""
		}
		// AX puts thread-id first. A later UUID may be a user-set title.
		id, rest, _ := strings.Cut(strings.TrimSpace(lines[end]), " · ")
		if !isUUID(id) {
			return ""
		}
		for item := range strings.SplitSeq(rest, " · ") {
			if isUUID(item) {
				return ""
			}
		}
		return id
	}
	return ""
}

// Ask about just this ID, not every thread in the user's history. A
// successful thread/read can also describe a saved but unloaded thread.
func loadedCodexID(h config.Harness, id, dir string) bool {
	if !filepath.IsAbs(dir) {
		return false
	}
	ctx, cancel := context.WithTimeout(context.Background(), 350*time.Millisecond)
	defer cancel()
	seen := map[string]bool{}
	for _, st := range h.EffectiveStores() {
		socket, err := CodexControlSocket(st)
		if err != nil || socket == "" || seen[socket] {
			continue
		}
		seen[socket] = true
		c, err := connectCodexControl(ctx, socket)
		if err != nil {
			continue
		}
		thread, err := c.readThread(id)
		c.Close()
		if err != nil || thread.ID != id || thread.Status.Type != "active" && thread.Status.Type != "idle" {
			continue
		}
		if !filepath.IsAbs(thread.Cwd) {
			return false
		}
		want, a := os.Stat(dir)
		got, b := os.Stat(thread.Cwd)
		return a == nil && b == nil && os.SameFile(want, got)
	}
	return false
}
