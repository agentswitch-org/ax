//go:build darwin || linux

package broker

import (
	"bytes"
	"cmp"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/agentswitch-org/ax/internal/axdir"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/live"
)

const maxCachedConfigBytes = 1 << 20

// identityConfigCache reuses a supervisor's parsed AX config only while the
// resolved path, store-affecting environment, existence, and exact file bytes
// match. Errors are never cached and invalidate any previously loaded config.
type identityConfigCache struct {
	mu     sync.Mutex
	loadFn func() (config.Config, error)
	valid  bool
	path   string
	envKey string
	exists bool
	data   []byte
	cfg    config.Config
}

func identityConfigEnvKey() string {
	keys := config.StoreEnvironmentKeys()
	var b strings.Builder
	write := func(v string) {
		b.WriteString(strconv.Itoa(len(v)))
		b.WriteByte(':')
		b.WriteString(v)
		b.WriteByte(';')
	}
	home, _ := os.UserHomeDir()
	write(os.Getenv("AX_CONFIG"))
	write(os.Getenv("XDG_CONFIG_HOME"))
	write(os.Getenv("HOME"))
	write(home)
	for _, k := range keys {
		write(os.Getenv(k))
	}
	return b.String()
}

func (c *identityConfigCache) invalidate() {
	c.mu.Lock()
	c.valid = false
	c.path = ""
	c.envKey = ""
	c.exists = false
	c.data = nil
	c.cfg = config.Config{}
	c.mu.Unlock()
}

func (c *identityConfigCache) load() (config.Config, error) {
	if c == nil {
		return config.Load()
	}
	path := config.Path()
	envKey := identityConfigEnvKey()
	data, err := os.ReadFile(path)
	if err != nil && !os.IsNotExist(err) {
		c.invalidate()
		return config.Config{}, err
	}
	exists := err == nil

	c.mu.Lock()
	if c.valid && c.path == path && c.envKey == envKey && c.exists == exists && (!exists || bytes.Equal(c.data, data)) {
		cfg := c.cfg
		c.mu.Unlock()
		return cfg, nil
	}
	loadFn := c.loadFn
	c.mu.Unlock()

	if loadFn == nil {
		loadFn = config.Load
	}
	cfg, err := loadFn()
	if err != nil {
		c.invalidate()
		return cfg, err
	}
	if exists && len(data) > maxCachedConfigBytes {
		c.invalidate()
		return cfg, nil
	}
	// Verify file bytes and environment stayed unchanged across loadFn so an
	// edit racing the parse can never populate a mismatched snapshot.
	afterPath := config.Path()
	afterEnv := identityConfigEnvKey()
	afterData, afterErr := os.ReadFile(afterPath)
	afterExists := afterErr == nil
	stable := (afterErr == nil || os.IsNotExist(afterErr)) &&
		afterPath == path && afterEnv == envKey && afterExists == exists &&
		(!exists || bytes.Equal(afterData, data))
	if !stable {
		c.invalidate()
		return cfg, nil
	}
	c.mu.Lock()
	c.valid = true
	c.path = path
	c.envKey = envKey
	c.exists = exists
	c.data = data
	c.cfg = cfg
	c.mu.Unlock()
	return cfg, nil
}

type identityState uint8

const (
	identityPending identityState = iota
	identityVerified
	identityVeto
	identityUnreadable
)

type exeReader func(int) (string, error)

// Darwin can return transient kern.procargs2 errors (EIO/EINVAL) during a
// live process's exec. Recover only transient errors with fresh same-birth
// proof under a short bound; never reuse a stale executable or sleep on
// exits, permanent errors, or generation changes.
func readPinnedExe(pid int, birth time.Time, exited <-chan struct{}, read exeReader) (string, error) {
	if pid <= 1 || birth.IsZero() || read == nil {
		return "", errStale
	}
	const maxWait = 50 * time.Millisecond
	wait := 250 * time.Microsecond
	var deadline time.Time
	for {
		if exited != nil {
			select {
			case <-exited:
				return "", errStale
			default:
			}
		}
		exe, err := read(pid)
		if !live.ProcessStartedAt(pid).Equal(birth) {
			return "", errStale
		}
		if err == nil {
			if exe == "" {
				return "", errStale
			}
			return exe, nil
		}
		if !errors.Is(err, live.ErrProcessReadTransient) {
			return "", err
		}
		now := time.Now()
		if deadline.IsZero() {
			deadline = now.Add(maxWait)
		}
		remaining := deadline.Sub(now)
		if remaining <= 0 {
			return "", err
		}
		sleep := min(wait, remaining)
		if exited != nil {
			timer := time.NewTimer(sleep)
			select {
			case <-exited:
				timer.Stop()
				return "", errStale
			case <-timer.C:
			}
		} else {
			time.Sleep(sleep)
		}
		wait = min(wait*2, 4*time.Millisecond)
	}
}

// Only harnesses with native identity evidence can change Session in place.
func (s Spec) nativeIdentityFormat() string {
	switch format := cmp.Or(s.Format, s.Harness); format {
	case "agy":
		return "antigravity"
	case "pi", "omp", "opencode", "claude", "grok", "codex", "antigravity":
		return format
	default:
		return ""
	}
}

func readFailureState(err error) identityState {
	if errors.Is(err, live.ErrProcessReadTransient) {
		return identityUnreadable
	}
	return identityVeto
}

// resolveIdentity runs inside the supervisor, with the PID it actually
// spawned. No report yet is distinct from a report vetoing the launch key.
// The supervisor must never fall back to that key after a verified report.
func resolveIdentity(s Spec, pid int) (string, bool) {
	id, state := resolveIdentityWith(s, pid, live.ProcessExePathErr, nil)
	switch state {
	case identityVerified:
		return id, true
	case identityPending:
		return "", false
	default:
		return s.ID, false
	}
}

func resolveIdentityWith(s Spec, pid int, leaderExe exeReader, cfgCache *identityConfigCache) (string, identityState) {
	if pid <= 1 || axdir.ValidateSessionID(s.ID) != nil {
		return "", identityVeto
	}
	format := s.nativeIdentityFormat()
	if format == "" {
		// Configured commands without a native route have the supervisor's
		// own Session identity. Never guess an ID from their command line.
		if !live.ProcessStartedAt(pid).IsZero() {
			return s.ID, identityVerified
		}
		return "", identityVeto
	}
	// npm distributions may keep Node as the process leader. Resolve the
	// direct foreground client before doing any native store work.
	owner := pid
	var birth time.Time
	if format == "codex" || format == "opencode" {
		exe, err := leaderExe(pid)
		if err != nil {
			return "", readFailureState(err)
		}
		if exe == "" {
			return "", identityVeto
		}
		switch filepath.Base(exe) {
		case "node", "nodejs":
			owner = foregroundChild(pid)
			if owner == 0 {
				return "", identityPending
			}
			if owner < 0 || filepath.Base(live.ProcessExePath(owner)) != format {
				return "", identityVeto
			}
			birth = live.ProcessStartedAt(owner)
			if birth.IsZero() {
				return "", identityVeto
			}
		}
	}
	h := config.Harness{Name: s.Harness, Format: format}
	if format != "omp" && format != "pi" && format != "opencode" {
		h = identityHarness(s, format, cfgCache)
		if len(h.Stores) == 0 {
			return "", identityVeto
		}
	}
	id, observed := live.SupervisedIdentity(h, s.ID, s.Dir, owner, s.Screen)
	if id == "" {
		if observed {
			return "", identityVeto
		}
		return "", identityPending
	}
	if owner != pid && (foregroundChild(pid) != owner || filepath.Base(live.ProcessExePath(owner)) != format || !live.ProcessStartedAt(owner).Equal(birth)) {
		return "", identityVeto
	}
	return id, identityVerified
}

// A wrapper may also run unrelated utilities. Never choose between two
// clients based on which one happened to publish its native evidence first.
func selectClient(owner, child int) int {
	exe := live.ProcessExePath(child)
	if exe == "" {
		return -1
	}
	switch filepath.Base(exe) {
	case "codex", "opencode":
		if owner != 0 {
			return -1
		}
		return child
	}
	return owner
}

// A detached resume can select a different account than the supervisor's
// environment. Limit native evidence to the selected, configured local store.
func identityHarness(s Spec, format string, cache *identityConfigCache) config.Harness {
	cfg, err := cache.load()
	if err != nil {
		return config.Harness{}
	}
	var key string
	switch format {
	case "claude":
		key = "CLAUDE_CONFIG_DIR="
	case "grok":
		key = "GROK_HOME="
	case "codex":
		key = "CODEX_HOME="
	}
	var selected string
	if key != "" {
		for _, kv := range slices.Backward(s.Env) {
			if v, ok := strings.CutPrefix(kv, key); ok {
				if v != "" {
					selected = config.ExpandHome(v)
					if !filepath.IsAbs(selected) {
						selected = filepath.Join(s.Dir, selected)
					}
				}
				break
			}
		}
	}
	for _, h := range cfg.Harnesses {
		if h.Format != format || h.Name != s.Harness && !(s.Harness == "antigravity" && h.Name == "agy") {
			continue
		}
		stores := make([]config.Store, 0, len(h.Stores))
		for _, st := range h.Stores {
			if st.Xlate != "" {
				continue
			}
			if selected != "" {
				root, ok := config.StoreRoot(format, st)
				if !ok || filepath.Clean(root) != filepath.Clean(selected) {
					continue
				}
			}
			stores = append(stores, st)
		}
		h.Stores = stores
		return h
	}
	return config.Harness{}
}
