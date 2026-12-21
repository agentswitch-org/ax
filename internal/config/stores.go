package config

import (
	"cmp"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

type Store struct {
	Glob    string
	DB      string
	Label   string
	Source  string
	Primary bool
	Xlate   string
	Root    string
}

type storeSpec struct {
	format        string
	dbEnv         string
	envVar        string
	homeSub       []string
	fileSub       []string
	extraFileSubs [][]string
	dbSub         []string
}

var storeSpecs = []storeSpec{
	{format: "claude", envVar: "CLAUDE_CONFIG_DIR", homeSub: []string{".claude"}, fileSub: []string{"projects", "*", "*.jsonl"}, extraFileSubs: [][]string{{"projects", "*", "*", "subagents", "agent-*.jsonl"}}},
	{format: "codex", envVar: "CODEX_HOME", homeSub: []string{".codex"}, fileSub: []string{"sessions", "*", "*", "*", "rollout-*.jsonl"}, extraFileSubs: [][]string{{"archived_sessions", "rollout-*.jsonl"}}},
	{format: "pi", envVar: "PI_CODING_AGENT_DIR", homeSub: []string{".pi", "agent"}, fileSub: []string{"sessions", "*", "*.jsonl"}, extraFileSubs: [][]string{{"sessions", "*", "*", "*", "run-*", "session.jsonl"}}},
	{format: "omp", envVar: "PI_CODING_AGENT_DIR", homeSub: []string{".omp", "agent"}, fileSub: []string{"sessions", "*", "*.jsonl"}, extraFileSubs: [][]string{{"sessions", "*", "*", "*.jsonl"}}},

	{format: "grok", envVar: "GROK_HOME", homeSub: []string{".grok"}, fileSub: []string{"sessions", "*", "*", "summary.json"}},
	{format: "opencode", dbEnv: "OPENCODE_DB", envVar: "XDG_DATA_HOME", homeSub: []string{".local", "share"}, dbSub: []string{"opencode", "opencode.db"}},
	{format: "antigravity", homeSub: []string{".gemini", "antigravity-cli"}, dbSub: []string{"conversation_summaries.db"}},
}

func specFor(format string) (storeSpec, bool) {
	for _, s := range storeSpecs {
		if s.format == format {
			return s, true
		}
	}
	return storeSpec{}, false
}

func sameStorePaths(a, b StringList) bool {
	return slices.EqualFunc(a, b, func(a, b string) bool {
		return filepath.Clean(ExpandHome(a)) == filepath.Clean(ExpandHome(b))
	})
}

func (s storeSpec) underRoot(root string) (glob, db string) {
	if len(s.dbSub) > 0 {
		return "", filepath.Join(append([]string{root}, s.dbSub...)...)
	}
	return filepath.Join(append([]string{root}, s.fileSub...)...), ""
}

func ResolveStores(cfg *Config, userStores map[string]bool) {
	for i := range cfg.Harnesses {
		h := &cfg.Harnesses[i]
		auto := cfg.AutoStoresOn() && !userStores[h.Name]
		h.Stores = buildStores(*h, auto)
	}
}

func buildStores(h Harness, auto bool) []Store {
	seen := map[string]int{}
	var out []Store
	push := func(st Store) {
		st.Glob, st.DB = ExpandHome(st.Glob), ExpandHome(st.DB)
		if st.Glob == "" && st.DB == "" {
			return
		}
		key := st.Glob + "\x00" + st.DB
		if i, exists := seen[key]; exists {
			if st.Label != "" {
				out[i].Label, out[i].Xlate, out[i].Root = st.Label, st.Xlate, st.Root
			}
			return
		}
		seen[key] = len(out)
		out = append(out, st)
	}

	spec, known := specFor(h.Format)

	if auto && spec.dbEnv != "" {
		if path := strings.TrimSpace(os.Getenv(spec.dbEnv)); path != "" && path != ":memory:" {
			st := Store{Source: "env:" + spec.dbEnv}
			root := os.Getenv(spec.envVar)
			if root == "" {
				home, _ := os.UserHomeDir()
				root = filepath.Join(append([]string{home}, spec.homeSub...)...)
			}
			if InWSL() {
				st.Xlate, st.Root = "win2unix", wslMountRoot()
				path, root = winToUnixWSL(path, st.Root), winToUnixWSL(root, st.Root)
			}
			if !filepath.IsAbs(path) {
				_, db := spec.underRoot(root)
				path = filepath.Join(filepath.Dir(db), path)
			}
			st.DB = path
			push(st)
		}
	}
	if auto && h.Format == "omp" {
		profile := cmp.Or(os.Getenv("OMP_PROFILE"), os.Getenv("PI_PROFILE"))
		if profile != "" && profile != "." && profile != ".." && filepath.Base(profile) == profile && !strings.ContainsAny(profile, `*?[]\/`) {
			glob, _ := spec.underRoot(filepath.Join("~", ".omp", "profiles", profile, "agent"))
			push(Store{Glob: glob, Source: "env:OMP_PROFILE"})
		}
	}
	if auto && known && spec.envVar != "" {
		if dir := strings.TrimSpace(os.Getenv(spec.envVar)); dir != "" {
			st := Store{Source: "env:" + spec.envVar}
			if InWSL() {
				st.Xlate, st.Root = "win2unix", wslMountRoot()
				dir = winToUnixWSL(dir, st.Root)
			}
			st.Glob, st.DB = spec.underRoot(ExpandHome(dir))
			push(st)
		}
	}
	for _, g := range h.Glob {
		push(Store{Glob: g, Source: "config"})
	}
	for _, db := range h.DB {
		push(Store{DB: db, Source: "config"})
	}
	if auto && known {
		for _, st := range foreignStores(spec) {
			push(st)
		}
		for _, st := range out {
			suffix := string(filepath.Separator) + filepath.Join(spec.fileSub...)
			if st.Glob == "" || !strings.HasSuffix(st.Glob, suffix) {
				continue
			}
			root := strings.TrimSuffix(st.Glob, suffix)
			for _, sub := range spec.extraFileSubs {
				extra := st
				extra.Glob = filepath.Join(append([]string{root}, sub...)...)
				push(extra)
			}
		}
	}
	if len(out) > 0 {
		out[0].Primary = true
	}
	return out
}

func foreignStores(spec storeSpec) []Store {
	var homes []string
	origin := Store{Source: "wsl-auto", Label: "wsl"}
	if InWSL() {
		homes = windowsHomesFromWSL()
		origin.Label, origin.Xlate, origin.Root = "win", "win2unix", wslMountRoot()
	} else {
		homes = wslHomesFromWindows()
	}
	var out []Store
	for _, home := range homes {
		st := origin
		st.Glob, st.DB = spec.underRoot(filepath.Join(append([]string{home}, spec.homeSub...)...))
		out = append(out, st)
	}
	return out
}

func (h Harness) EffectiveStores() []Store {
	if len(h.Stores) > 0 {
		return h.Stores
	}
	return buildStores(h, false)
}

func (h Harness) TranscriptStore(path string) (Store, bool) {
	if path == "" {
		return Store{}, false
	}
	// Grok indexes the summary but reads the adjacent ACP transcript.
	if h.Format == "grok" && filepath.Base(path) == "updates.jsonl" {
		path = filepath.Join(filepath.Dir(path), "summary.json")
	}
	for _, st := range h.EffectiveStores() {
		match, err := filepath.Match(st.Glob, path)
		if err == nil && match || st.DB != "" && filepath.Clean(st.DB) == filepath.Clean(path) {
			return st, true
		}
	}
	return Store{}, false
}

// StoreRoot returns the filesystem root directory backing st for a known format,
// stripping any known glob suffix (or taking filepath.Dir of a database store).
func StoreRoot(format string, st Store) (string, bool) {
	spec, ok := specFor(format)
	if !ok {
		return "", false
	}
	if st.Glob != "" && len(spec.fileSub) > 0 {
		slashGlob := filepath.ToSlash(st.Glob)
		for _, sub := range append([][]string{spec.fileSub}, spec.extraFileSubs...) {
			suffix := "/" + strings.Join(sub, "/")
			if dir, trimmed := strings.CutSuffix(slashGlob, suffix); trimmed {
				root := cmp.Or(filepath.FromSlash(dir), string(filepath.Separator))
				if strings.ContainsAny(root, "*?[") {
					return "", false
				}
				return root, true
			}
		}
		return "", false
	}
	if st.DB != "" {
		return filepath.Dir(st.DB), true
	}
	return "", false
}

func (h Harness) TranscriptEnv(path string) (name, value string) {
	st, ok := h.TranscriptStore(path)
	if !ok {
		return "", ""
	}
	spec, ok := specFor(h.Format)
	if ok && spec.dbEnv != "" && st.DB != "" {
		return spec.dbEnv, st.DB
	}
	if !ok || len(spec.fileSub) == 0 || spec.envVar == "" {
		return "", ""
	}
	root, ok := StoreRoot(h.Format, st)
	if !ok {
		return "", ""
	}
	root, err := filepath.Abs(root)
	if err != nil {
		return "", ""
	}
	home, err := os.UserHomeDir()
	if err == nil && root == filepath.Join(append([]string{home}, spec.homeSub...)...) {
		inherited := os.Getenv(spec.envVar)
		if inherited == "" {
			return "", ""
		}
		if filepath.Clean(inherited) != root {
			return spec.envVar, ""
		}
	}
	return spec.envVar, root
}

func MountRoot() string {
	if InWSL() {
		return wslMountRoot()
	}
	return ""
}

func TranslateCwd(st Store, dir string) string {
	if st.Xlate == "win2unix" {
		return winToUnixWSL(dir, st.Root)
	}
	return dir
}

func StoreEnvironmentKeys() []string {
	keys := []string{"OMP_PROFILE", "PI_PROFILE"}
	for _, spec := range storeSpecs {
		for _, key := range []string{spec.dbEnv, spec.envVar} {
			if key != "" && !slices.Contains(keys, key) {
				keys = append(keys, key)
			}
		}
	}
	return keys
}
