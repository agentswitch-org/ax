package app

import (
	"cmp"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/agentswitch-org/ax/internal/agentfeed"
	"github.com/agentswitch-org/ax/internal/axdir"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/meta"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/notify"
	"github.com/agentswitch-org/ax/internal/service"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/state"
)

const (
	hookMediaStageTurnLimit = 12
	hookMediaStageMaxFiles  = 16
	hookMediaStageTimeout   = 1500 * time.Millisecond
)

func (a App) HookState(args []string) {
	if len(args) == 0 {
		return
	}
	var payload struct {
		SessionID      string `json:"session_id"`
		Event          string `json:"hook_event_name"`
		Notification   string `json:"notification_type"`
		AgentID        string `json:"agent_id"`
		Cwd            string `json:"cwd"`
		TranscriptPath string `json:"transcript_path"`
	}
	if err := json.NewDecoder(os.Stdin).Decode(&payload); err != nil && err != io.EOF {
		fmt.Fprintln(os.Stderr, "ax: invalid hook payload:", err)
		return
	}
	activity := args[0]
	if activity == "blocked" {
		if (payload.Event == "Notification" || payload.Notification != "") && payload.Notification != "permission_prompt" && payload.Notification != "elicitation_dialog" {
			return
		}
		activity = "input"
	}
	if payload.AgentID == "" {
		if closeFeed := agentfeed.ClaudeHook(payload.SessionID, payload.Event, activity); closeFeed != nil {
			defer closeFeed()
		}
	}
	id := payload.SessionID
	if id == "" {
		id = os.Getenv("AX_SESSION_ID")
	}
	if id == "" {
		return
	}
	wasBlocked := state.Blocked(id)
	if err := state.WriteHook(id, activity); err != nil {
		fmt.Fprintln(os.Stderr, "ax:", err)
		return
	}
	mux.RememberCurrentPane(id, 0)
	if activity == "input" && !wasBlocked {
		cfg, err := config.Load()
		if err != nil {
			fmt.Fprintln(os.Stderr, "ax:", err)
			return
		}
		m := meta.Load(id)
		notify.Fire(cfg.Notify, notify.Event{ID: id, State: notify.NeedsYou, Summary: m.Name, Name: m.Name, Group: m.Group})
	}
	if isTurnCompletionHook(activity, payload.Event) {
		stageHookSessionMedia(id, payload.Cwd, payload.TranscriptPath, nil)
	}
}

func isTurnCompletionHook(activity, event string) bool {
	switch activity {
	case "stop", "idle", "done":
		return true
	}
	return event == "Stop" || event == "SubagentStop"
}

func inferHookTranscriptFormat(path string) string {
	slash := filepath.ToSlash(path)
	switch {
	case strings.Contains(slash, "/.codex/"):
		return "codex"
	case strings.Contains(slash, "/.pi/"):
		return "pi"
	case strings.Contains(slash, "/.omp/"):
		return "omp"
	default:
		return "claude"
	}
}

func stageHookSessionMedia(id, cwd, transcriptPath string, isProtected func(string) bool) {
	if id == "" {
		return
	}
	if isProtected == nil {
		if runtime.GOOS != "darwin" {
			return
		}
		isProtected = service.IsProtectedMediaPath
	}
	if cwd != "" && !isProtected(cwd) {
		return
	}
	var cfg config.Config
	var sess session.Session
	if cwd != "" && transcriptPath != "" {
		sess = session.Session{
			Details: session.Details{ID: id, Dir: cwd},
			Format:  inferHookTranscriptFormat(transcriptPath),
			File:    transcriptPath,
		}
	} else {
		var err error
		cfg, err = config.Load()
		if err != nil {
			return
		}
		for _, s := range session.Index(cfg) {
			if s.Host == "" && s.ID == id {
				sess = s
				break
			}
		}
		if sess.ID == "" {
			return
		}
		if sess.Dir == "" {
			sess.Dir = cwd
		}
		if sess.File == "" {
			sess.File = transcriptPath
		}
	}
	if sess.Dir == "" || !isProtected(sess.Dir) {
		return
	}
	turns := service.RecentNormTurns(cfg, sess, hookMediaStageTurnLimit)
	if len(turns) == 0 {
		return
	}
	_, _ = service.StageSessionMediaWithOptions(sess, turns, service.MediaStageOptions{
		IsProtected: isProtected,
		MaxFiles:    hookMediaStageMaxFiles,
		Timeout:     hookMediaStageTimeout,
	})
}

func (a App) Hook(args []string) {
	if len(args) < 2 || args[0] != "install" {
		exitf(2, "usage: ax hook install <harness>")
	}
	switch args[1] {
	case "opencode":
		exitOnError(installOpenCodeHook(), 1, "ax:")
		fmt.Println("installed AgentSwitch OpenCode v2 TUI plugin at", openCodeHookPath())
	case "claude":
		exitOnError(installClaudeHook(), 1, "ax:")
		fmt.Println("installed ax state hooks into", claudeSettingsPath())
	default:
		exitf(2, "ax: no hook for %q; its state falls back to output inference", args[1])
	}
}

func claudeSettingsPath() string {
	return filepath.Join(config.ExpandHome(cmp.Or(os.Getenv("CLAUDE_CONFIG_DIR"), "~/.claude")), "settings.json")
}

func installClaudeHook() error {
	path := claudeSettingsPath()
	m := map[string]any{}
	if err := axdir.ReadJSON(path, &m); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("read %s: %w", path, err)
	}
	if m == nil {
		return fmt.Errorf("%s must contain a JSON object", path)
	}
	hooks, ok := m["hooks"].(map[string]any)
	if m["hooks"] != nil && !ok {
		return fmt.Errorf("%s: hooks must be an object", path)
	}
	if hooks == nil {
		hooks = map[string]any{}
	}
	events := map[string]string{
		"UserPromptSubmit": "working",
		"Stop":             "stop",
		"SubagentStop":     "idle",
		"Notification":     "blocked",
	}
	for ev, st := range events {
		cmd := "ax hookstate " + st

		list, ok := hooks[ev].([]any)
		if hooks[ev] != nil && !ok {
			return fmt.Errorf("%s: hooks.%s must be an array", path, ev)
		}
		list = withoutAxHookstate(list)
		entry := map[string]any{"hooks": []any{map[string]any{"type": "command", "command": cmd}}}
		hooks[ev] = append(list, entry)
	}
	m["hooks"] = hooks
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	data, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	mode := os.FileMode(0o600)
	if info, err := os.Stat(path); err == nil {
		mode = info.Mode().Perm()
	}
	return axdir.WriteFileAtomic(path, data, mode)
}

func withoutAxHookstate(list []any) []any {
	return slices.DeleteFunc(list, func(group any) bool {
		g, _ := group.(map[string]any)
		hooks, _ := g["hooks"].([]any)
		before := len(hooks)
		hooks = slices.DeleteFunc(hooks, func(hook any) bool {
			h, _ := hook.(map[string]any)
			command, _ := h["command"].(string)
			switch strings.Join(strings.Fields(command), " ") {
			case "ax hookstate working", "ax hookstate idle", "ax hookstate stop", "ax hookstate blocked", "ax hookstate done", "ax hookstate failed":
				return h["type"] == "command"
			}
			return false
		})
		if len(hooks) == before {
			return false
		}
		g["hooks"] = hooks
		return len(hooks) == 0
	})
}
