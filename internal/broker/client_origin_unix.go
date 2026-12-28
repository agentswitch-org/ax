//go:build darwin || linux

package broker

import (
	"cmp"
	"context"
	"crypto/sha256"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"

	"golang.org/x/term"
)

func opaqueID(kind, source string) string {
	sum := sha256.Sum256([]byte(kind + "\x00" + source))
	return fmt.Sprintf("%x", sum[:16])
}

// Only the supervisor turns a source into a durable ID. Never store source
// strings, socket paths or environment dumps, or accept a PID over the wire.
func actor(origin ClientOrigin, pid int) ClientRecord {
	if pid <= 1 {
		pid = 0
	}
	switch origin.Kind {
	case "tty", "cli", "local", "http", "web", "mcp", "acp", "rpc", "ssh":
	default:
		origin = ClientOrigin{}
	}
	if origin.ID == "" {
		return ClientRecord{ClientOrigin: ClientOrigin{Kind: "unknown"}, PID: pid}
	}
	origin.ID = opaqueID(origin.Kind, origin.ID)
	if loc := origin.Location; len(loc) > 256 || !utf8.ValidString(loc) || strings.IndexFunc(loc, unicode.IsControl) >= 0 {
		origin.Location = ""
	}
	return ClientRecord{ClientOrigin: origin, PID: pid}
}

func requestOrigin(ctx context.Context, kind string) ClientOrigin {
	if o := ClientOriginFrom(ctx); o.Kind != "" && o.ID != "" {
		return o
	}
	if kind == "tty" || kind == "start" && term.IsTerminal(int(os.Stdin.Fd())) {
		return terminalOrigin(ctx)
	}
	if kind == "start" {
		kind = "local"
	}
	// Repeated calls from a shell share a source, not one ID per invocation.
	return ClientOrigin{Kind: kind, ID: fmt.Sprintf("parent:%d", os.Getppid())}
}

func terminalOrigin(ctx context.Context) ClientOrigin {
	get := os.Getenv
	mux, instance, pane, window := "", "", "", ""
	switch {
	case get("TMUX") != "" && get("TMUX_PANE") != "":
		mux, pane = "tmux", get("TMUX_PANE")
		// TMUX = socket,server-pid,session-number. A pane can move between
		// windows or sessions without becoming a new logical client.
		instance = get("TMUX")
		if i := strings.LastIndexByte(instance, ','); i >= 0 {
			instance = instance[:i]
		}
		if i := strings.LastIndexByte(instance, ','); i >= 0 && filepath.IsAbs(instance[:i]) && strings.HasPrefix(pane, "%") {
			if _, err := strconv.ParseUint(pane[1:], 10, 64); err == nil {
				probe, cancel := context.WithTimeout(ctx, 200*time.Millisecond)
				defer cancel()
				cmd := exec.CommandContext(probe, "tmux", "-S", instance[:i], "display-message", "-p", "-t", pane, "#{pane_id} #{window_id}")
				if out, err := cmd.Output(); err == nil {
					if p, w, ok := strings.Cut(strings.TrimSpace(string(out)), " "); ok && p == pane {
						window = w
					}
				}
			}
		}
	case get("ZELLIJ_PANE_ID") != "":
		mux, instance, pane = "zellij", cmp.Or(get("ZELLIJ_SESSION_ID"), get("ZELLIJ_SESSION_NAME")), get("ZELLIJ_PANE_ID")
	case get("HERDR_SOCKET_PATH") != "":
		mux, instance, pane = "herdr", get("HERDR_SOCKET_PATH"), cmp.Or(get("HERDR_PANE_ID"), get("HERDR_ACTIVE_PANE_ID"))
	case get("HC_TERMINAL_ID") != "":
		mux, instance, pane = "herdr-app", cmp.Or(get("HC_SOCKET"), get("HERDR_APP_HOME")), get("HC_TERMINAL_ID")
	case get("TERM_PROGRAM") == "tern" && get("TERN_PANE") != "":
		mux, instance, pane, window = "tern", cmp.Or(get("TERN_DAEMON_SOCKET"), get("TERN_PANE_SOCKET")), get("TERN_PANE"), get("TERN_WINDOW_KEY")
	case get("TERM_PROGRAM") == "rex" && get("REX_BLOCK") != "":
		mux, instance, pane = "rex", get("REX_SERVER"), get("REX_BLOCK")
	}
	if pane != "" {
		source := mux + ":" + opaqueID(mux, instance) + "/pane:" + pane
		loc := source
		if window != "" {
			loc += "/window:" + window
		}
		return ClientOrigin{Kind: "tty", ID: source, Location: loc}
	}
	if st, err := os.Stdin.Stat(); err == nil {
		return ClientOrigin{Kind: "tty", ID: fmt.Sprintf("tty:%d", st.Sys().(*syscall.Stat_t).Rdev)}
	}
	return ClientOrigin{}
}
