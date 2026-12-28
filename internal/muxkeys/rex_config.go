package muxkeys

import (
	"bytes"
	"cmp"
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/agentswitch-org/ax/internal/rexcli"
)

//go:embed rex.lua
var rexLua string

const (
	rexStart  = "-- >>> ax-managed-bindings (do not edit between markers)"
	rexEnd    = "-- <<< ax-managed-bindings"
	rexHeader = rexStart + "\ndo\nlocal config = rex.json.decode("
)

type rexConfig struct {
	Command string                 `json:"command"`
	Keys    map[string]rexShortcut `json:"keys"`
}

func (cfg rexConfig) render() (string, error) {
	data, err := json.Marshal(cfg)
	if err != nil {
		return "", err
	}
	return rexHeader + strconv.Quote(string(data)) + ")\n" + rexLua + "end\n" + rexEnd + "\n", nil
}

func rexBlock(raw []byte) (string, int, error) {
	text := string(raw)
	start, end := strings.Index(text, rexStart), strings.Index(text, rexEnd)
	if start < 0 && end < 0 {
		return "", 0, nil
	}
	if start < 0 || end <= start || strings.Count(text, rexStart) != 1 || strings.Count(text, rexEnd) != 1 ||
		start > 0 && text[start-1] != '\n' || !strings.HasPrefix(text[end:], rexEnd+"\n") {
		return "", 0, errors.New("invalid AgentSwitch markers in Rex config; resolve the conflict before applying")
	}
	return text[start : end+len(rexEnd)+1], strings.Count(text[:start], "\n") + 1, nil
}

func parseRexBlock(block string) (rexConfig, error) {
	var cfg rexConfig
	header, ok := strings.CutPrefix(block, rexHeader)
	quoted, _, found := strings.Cut(header, ")\n")
	data, err := strconv.Unquote(quoted)
	if !ok || !found || err != nil || json.Unmarshal([]byte(data), &cfg) != nil || cfg.Keys == nil {
		return cfg, errors.New("unexpected AgentSwitch Rex keymap; move the managed block aside before applying")
	}
	return cfg, nil
}

func rexRun(args ...string) ([]byte, error) {
	exe, err := rexcli.LookPath()
	if err != nil {
		return nil, fmt.Errorf("find Rex CLI: %w", err)
	}
	flags := []string{"--autostart=false"}
	if server := os.Getenv("REX_SERVER"); server != "" {
		if !strings.HasPrefix(server, "unix:///") && !strings.HasPrefix(server, "npipe://") {
			return nil, errors.New("Rex bindings require a local server")
		}
		// An environment hint can fall back to another server. Pin the endpoint.
		flags = append(flags, "--server", server)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, exe, append(flags, args...)...).Output()
	if err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			return nil, fmt.Errorf("rex %s: %w: %s", args[0], err, bytes.TrimSpace(exit.Stderr))
		}
		return nil, err
	}
	return out, nil
}

type rexResponse struct {
	Config struct {
		Path     string
		Instance string `json:"instance_id"`
	}
	Instance string `json:"instance_id"`
	Bindings []struct {
		Keys                 []string
		Action, Mode, Source string
		Args                 map[string]any
	}
	Diagnostics []struct{ Severity, Message string }
}

func rexAPI(method, args string) (rexResponse, error) {
	var result rexResponse
	data, err := rexRun("api", "call", method, args)
	if err != nil {
		return result, err
	}
	if err := json.Unmarshal(data, &result); err != nil {
		return result, err
	}
	for _, d := range result.Diagnostics {
		if d.Severity == "error" {
			return result, fmt.Errorf("Rex config: %s", d.Message)
		}
	}
	return result, nil
}

func rexKeymap() (rexResponse, error) {
	m, err := rexAPI("client.keymap", `{"server_actions":"none"}`)
	if err != nil {
		return m, err
	}
	if !filepath.IsAbs(m.Config.Path) || m.Config.Instance == "" {
		return m, errors.New("Rex did not identify its active configuration")
	}
	if path := os.Getenv("REX_CONFIG"); path != "" {
		requested, err := resolveSymlinkTarget(path)
		active, other := resolveSymlinkTarget(m.Config.Path)
		if err != nil || other != nil || requested != active {
			return m, errors.New("REX_CONFIG does not match the running Rex server; refusing to use a different configuration")
		}
	}
	return m, nil
}

func rexAvailable() bool {
	if _, err := rexcli.LookPath(); err != nil {
		return false
	}
	if os.Getenv("REX_BLOCK") != "" || os.Getenv("REX_SERVER") != "" || os.Getenv("REX_CONFIG") != "" {
		return true
	}
	m, err := rexKeymap()
	return err == nil && len(m.Bindings) > 0
}

// The server resolves require(), unbinds and overrides. Use the first
// effective binding, never infer an action from a user-authored Lua function.
func (m rexResponse) active(raw []byte) rexConfig {
	active := rexConfig{Keys: make(map[string]rexShortcut)}
	block, start, err := rexBlock(raw)
	var managed rexConfig
	if err == nil && block != "" {
		if cfg, err := parseRexBlock(block); err == nil {
			if rendered, err := cfg.render(); err == nil && rendered == block {
				managed, active.Command = cfg, cfg.Command
			}
		}
	}
	end := start + strings.Count(block, "\n")
	// A newer sequence masks an immediate action on its first stroke,
	// and a newer immediate action prevents older sequences from starting.
	prefixes := make(map[string]bool)
bindings:
	for _, b := range m.Bindings {
		mode := ""
		if b.Mode != "" {
			mode = b.Mode + "/"
		}
		key := mode + strings.Join(b.Keys, ">")
		if _, taken := active.Keys[key]; taken || prefixes[key] {
			continue
		}
		for i := 1; i < len(b.Keys); i++ {
			prefix := mode + strings.Join(b.Keys[:i], ">")
			if _, taken := active.Keys[prefix]; taken {
				continue bindings
			}
			prefixes[prefix] = true
		}
		r := rexShortcut{Action: b.Action, Args: b.Args}
		if saved, ok := managed.Keys[key]; ok {
			line, _ := strconv.Atoi(strings.TrimPrefix(b.Source, filepath.Base(m.Config.Path)+":"))
			if line >= start && line < end && (b.Action == "client.key.forward" || b.Action == saved.Action && sameValue(b.Args, saved.Args)) {
				r = saved
			}
		}
		active.Keys[key] = r
	}
	return active
}

func loadRex() (string, rexConfig, error) {
	m, err := rexKeymap()
	if err != nil {
		return "", rexConfig{}, err
	}
	raw, err := os.ReadFile(m.Config.Path)
	if err != nil && !os.IsNotExist(err) {
		return "", rexConfig{}, err
	}
	return m.Config.Path, m.active(raw), nil
}

func readRex() (History, error) {
	_, cfg, err := loadRex()
	if err != nil {
		return History{}, err
	}
	return rexHistory(cfg), nil
}

func rexHistory(cfg rexConfig) History {
	keys := make(map[string]sequenceBinding, len(cfg.Keys))
	for key, r := range cfg.Keys {
		keys[key] = sequenceBinding{rexCanonical(r), r.Repeat}
	}
	return sequenceHistory("rex", keys, parseRexChord)
}

func rexEdit(h History, launcher bool, exe string) keymapEdit {
	return func(raw []byte, old ownership) ([]byte, ownership, error) {
		block, _, err := rexBlock(raw)
		if err != nil {
			return nil, nil, err
		}
		cfg := rexConfig{Keys: make(map[string]rexShortcut)}
		if block != "" {
			if old["rex"].After != digest(block) {
				return nil, nil, errors.New("Rex managed bindings were edited outside AgentSwitch; move the block aside before applying")
			}
			if launcher {
				cfg, err = parseRexBlock(block)
				if err != nil {
					return nil, nil, err
				}
			}
		}
		cfg.Command = exe
		for _, g := range h.installable("rex") {
			prefixes := []string{h.Prefix}
			if g.Binding.Table == "prefix" && h.Prefix2 != "" && h.Prefix2 != "None" && h.Prefix2 != h.Prefix {
				prefixes = append(prefixes, h.Prefix2)
			}
			for _, prefix := range prefixes {
				key, shortcut := rexBinding(prefix, g)
				if prefix != h.Prefix && g.Binding.Action == "send-prefix" {
					// Even through prefix2, plain send-prefix sends the primary key.
					_, shortcut = rexBinding(h.Prefix, g)
				}
				if key == "" || shortcut.Action == "" {
					return nil, nil, fmt.Errorf("invalid Rex binding %s", g.Label(prefix))
				}
				for other, prev := range cfg.Keys {
					if key == other && !sameValue(shortcut, prev) || strings.HasPrefix(other, key+">") || strings.HasPrefix(key, other+">") {
						return nil, nil, fmt.Errorf("conflicting Rex shortcuts %s and %s", key, other)
					}
				}
				cfg.Keys[key] = shortcut
			}
		}
		nextBlock, err := cfg.render()
		if err != nil {
			return nil, nil, err
		}
		next, err := replaceManagedBlock(raw, rexStart, rexEnd, nextBlock)
		return next, ownership{"rex": {After: digest(nextBlock)}}, err
	}
}

func applyRex(h History, launcher bool) error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	m, err := rexKeymap()
	if err != nil {
		return err
	}
	h.Prefix = cmp.Or(h.Prefix, "C-s")
	validate := func(next []byte) error {
		return validateWithTempFile(filepath.Dir(m.Config.Path), ".ax-check-*.lua", next, func(tmp string) error {
			_, err := rexRun("config", "check", tmp)
			return err
		})
	}
	reload := func() error {
		// A failed reload can leave error diagnostics on client.keymap. Check
		// identity independently so restoring a known-good file can still reload.
		current, err := rexAPI("server.status", "{}")
		if err != nil {
			return err
		}
		if current.Instance != m.Config.Instance {
			return errors.New("Rex server or config changed during apply")
		}
		_, err = rexAPI("server.config_reload", "{}")
		return err
	}
	return updateKeymap(m.Config.Path, true, rexEdit(h, launcher, exe), validate, reload, func() error {
		return checkApplied("rex", h, exe)
	})
}
