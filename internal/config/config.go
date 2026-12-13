package config

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/BurntSushi/toml"
	"github.com/agentswitch-org/ax/internal/notify"
	"github.com/agentswitch-org/ax/internal/shell"
)

type Harness struct {
	Name               string         `toml:"name"`
	Glob               StringList     `toml:"glob"`
	IDRe               string         `toml:"id_regex"`
	Format             string         `toml:"format"`
	DB                 StringList     `toml:"db"`
	Stores             []Store        `toml:"-"`
	Resume             string         `toml:"resume"`
	IsolationArg       string         `toml:"isolation_arg"`
	ResumeArgv         []string       `toml:"resume_argv"`
	LaunchArgv         []string       `toml:"launch_argv"`
	Launch             string         `toml:"launch"`
	Args               string         `toml:"args"`
	WaitingRe          string         `toml:"waiting_re"`
	SkipPermissions    string         `toml:"skip_permissions"`
	AlwaysYOLO         bool           `toml:"always_yolo"` // no built-in approval gate, not merely a missing on/off pair
	GuardedPermissions string         `toml:"guarded_permissions"`
	ContextWindows     map[string]int `toml:"context_windows"` // exact local model ID => deployed token limit
}

type Host struct {
	Name      string `toml:"name"`
	Transport string `toml:"transport"`
	Ax        string `toml:"ax"`
	RawArgv   bool   `toml:"raw_argv"`
	Shell     string `toml:"shell"`
}

// Adapter configures an explicitly enabled external harness or mux plugin
// executable speaking AX's versioned JSON-RPC 2.0 stdio protocol.
type Adapter struct {
	Name      string            `toml:"name"`
	Kind      string            `toml:"kind"` // "harness" or "mux"
	Exec      []string          `toml:"exec"`
	Enabled   *bool             `toml:"enabled"`
	Env       map[string]string `toml:"env"`
	TimeoutMS int               `toml:"timeout_ms"`
}

func (a Adapter) IsEnabled() bool { return a.Enabled == nil || *a.Enabled }

type Config struct {
	LargeSkullFont    bool                  `toml:"large_skull_font"` // opt in only with the generated AX Badge terminal face
	PopupVim          *bool                 `toml:"popup_vim"`
	MuxBindingHistory *bool                 `toml:"mux_binding_history"`
	Layout            string                `toml:"layout"`
	DefaultLocation   string                `toml:"default_location"`
	Mouse             *bool                 `toml:"mouse"`
	Harnesses         []Harness             `toml:"harness"`
	Adapters          []Adapter             `toml:"adapter"`
	Hosts             []Host                `toml:"host"`
	Columns           []string              `toml:"columns"`
	ColumnDefaults    []ColumnDefault       `toml:"column"`
	ColWidths         map[string]int        `toml:"-"`
	Keys              map[string]StringList `toml:"keys"`
	Shell             string                `toml:"shell"`
	Notify            notify.Config         `toml:"notify"`
	Mux               string                `toml:"mux"`
	MuxPrefix         string                `toml:"mux_prefix"`
	MuxGroup          string                `toml:"mux_group"`
	TmuxCloseOnExit   bool                  `toml:"tmux_close_on_exit"`
	MuxCloseOnExit    bool                  `toml:"mux_close_on_exit"`
	Binds             []Bind                `toml:"bind"`
	DefaultHarness    string                `toml:"default_harness"`
	Offline           bool                  `toml:"offline"`
	AutoStores        *bool                 `toml:"auto_stores"`
}

func (c Config) PopupVimOn() bool { return c.PopupVim == nil || *c.PopupVim }

func (c Config) AutoStoresOn() bool {
	return c.AutoStores == nil || *c.AutoStores
}

// EnabledAdapters returns explicitly configured and enabled external adapters
// matching kind ("harness" or "mux", or all when kind is empty).
func (c Config) EnabledAdapters(kind string) []Adapter {
	var out []Adapter
	for _, a := range c.Adapters {
		if !a.IsEnabled() {
			continue
		}
		if kind == "" || a.Kind == kind {
			out = append(out, a)
		}
	}
	return out
}

// AdapterByName returns the enabled external adapter matching name and kind.
func (c Config) AdapterByName(kind, name string) (Adapter, bool) {
	for _, a := range c.Adapters {
		if a.IsEnabled() && a.Kind == kind && a.Name == name {
			return a, true
		}
	}
	return Adapter{}, false
}

type ColumnDefault struct {
	Key     string `toml:"key"`
	Width   int    `toml:"width"`
	Visible *bool  `toml:"visible"`
}

type Bind struct {
	Key  string `toml:"key"`
	Run  string `toml:"run"`
	File string `toml:"file"`
}

type StringList []string

func (s *StringList) UnmarshalTOML(v any) error {
	switch x := v.(type) {
	case string:
		*s = StringList{x}
	case []any:
		out := make(StringList, 0, len(x))
		for i, e := range x {
			str, ok := e.(string)
			if !ok {
				return fmt.Errorf("array entry %d must be a string, got %T", i+1, e)
			}
			out = append(out, str)
		}
		*s = out
	default:
		return fmt.Errorf("expected a string or array of strings, got %T", v)
	}
	return nil
}

func Default() Config {
	return Config{Harnesses: defaultHarnesses(), DefaultLocation: "live"}
}

func Path() string {
	if x := os.Getenv("AX_CONFIG"); x != "" {
		return x
	}
	base := os.Getenv("XDG_CONFIG_HOME")
	if base == "" {
		home, _ := os.UserHomeDir()
		base = filepath.Join(home, ".config")
	}
	return filepath.Join(base, "ax", "config.toml")
}

func Load() (Config, error) {
	cfg := Default()
	data, err := os.ReadFile(Path())
	if err != nil {
		if !os.IsNotExist(err) {
			return cfg, err
		}
		ResolveStores(&cfg, nil)
		return cfg, nil
	}
	user := struct {
		Config
		Harnesses []toml.Primitive `toml:"harness"`
	}{Config: cfg}
	md, err := toml.Decode(string(data), &user)
	if err != nil {
		return cfg, err
	}
	cfg = user.Config
	if cfg.Layout != "" && cfg.Layout != "stacked" && cfg.Layout != "side-by-side" {
		return cfg, fmt.Errorf("layout must be stacked or side-by-side, got %q", cfg.Layout)
	}
	if cfg.DefaultLocation != "live" && cfg.DefaultLocation != "all" {
		return cfg, fmt.Errorf("default_location must be live or all, got %q", cfg.DefaultLocation)
	}
	userStores := map[string]bool{}
	for _, raw := range user.Harnesses {
		var fields struct {
			Name       string      `toml:"name"`
			Resume     *string     `toml:"resume"`
			Launch     *string     `toml:"launch"`
			ResumeArgv *[]string   `toml:"resume_argv"`
			LaunchArgv *[]string   `toml:"launch_argv"`
			Glob       *StringList `toml:"glob"`
			DB         *StringList `toml:"db"`
		}
		if err := md.PrimitiveDecode(raw, &fields); err != nil {
			return cfg, err
		}
		if strings.TrimSpace(fields.Name) == "" {
			return cfg, fmt.Errorf("harness entry must have a non-empty name")
		}
		aliased := false
		index := slices.IndexFunc(cfg.Harnesses, func(h Harness) bool { return h.Name == fields.Name })
		if index < 0 && fields.Name == "antigravity" {
			index = slices.IndexFunc(cfg.Harnesses, func(h Harness) bool { return h.Name == "agy" && h.Format == "antigravity" })
			aliased = index >= 0
		}
		base := Harness{}
		if index >= 0 {
			base = cfg.Harnesses[index]
		}
		before := base
		if fields.Resume != nil && fields.ResumeArgv == nil {
			base.ResumeArgv = nil
		}
		if fields.ResumeArgv != nil && fields.Resume == nil {
			base.Resume = ""
		}
		if fields.Launch != nil && fields.LaunchArgv == nil {
			base.LaunchArgv = nil
		}
		if fields.LaunchArgv != nil && fields.Launch == nil {
			base.Launch = ""
		}
		if err := md.PrimitiveDecode(raw, &base); err != nil {
			return cfg, err
		}
		if aliased {
			base.Name = "agy"
		}
		if index >= 0 {
			if !sameStorePaths(before.Glob, base.Glob) || !sameStorePaths(before.DB, base.DB) {
				userStores[base.Name] = true
			}
			cfg.Harnesses[index] = base
		} else {
			cfg.Harnesses = append(cfg.Harnesses, base)
			userStores[base.Name] = fields.Glob != nil || fields.DB != nil
		}
	}
	if cfg.DefaultHarness == "antigravity" && !slices.ContainsFunc(cfg.Harnesses, func(h Harness) bool { return h.Name == "antigravity" }) {
		cfg.DefaultHarness = "agy"
	}
	seenAdapters := map[string]bool{}
	for i := range cfg.Adapters {
		a := &cfg.Adapters[i]
		a.Name = strings.TrimSpace(a.Name)
		a.Kind = strings.ToLower(strings.TrimSpace(a.Kind))
		if a.Name == "" {
			return cfg, fmt.Errorf("adapter entry must have a non-empty name")
		}
		if a.Kind != "harness" && a.Kind != "mux" {
			return cfg, fmt.Errorf("adapter %q kind must be \"harness\" or \"mux\", got %q", a.Name, a.Kind)
		}
		if len(a.Exec) == 0 || strings.TrimSpace(a.Exec[0]) == "" {
			return cfg, fmt.Errorf("adapter %q must specify a non-empty exec argv", a.Name)
		}
		a.Exec[0] = ExpandHome(strings.TrimSpace(a.Exec[0]))
		key := a.Kind + ":" + a.Name
		if seenAdapters[key] {
			return cfg, fmt.Errorf("duplicate %s adapter %q", a.Kind, a.Name)
		}
		seenAdapters[key] = true
		if a.IsEnabled() && a.Kind == "harness" {
			format := "adapter:" + a.Name
			idx := slices.IndexFunc(cfg.Harnesses, func(h Harness) bool { return h.Name == a.Name })
			if idx >= 0 {
				cfg.Harnesses[idx].Format = format
			} else {
				cfg.Harnesses = append(cfg.Harnesses, Harness{
					Name:   a.Name,
					Format: format,
				})
			}
		}
	}
	ResolveStores(&cfg, userStores)
	return cfg, nil
}

func ExpandHome(p string) string {
	if p == "~" {
		if home, err := os.UserHomeDir(); err == nil && home != "" {
			return home
		}
		return p
	}
	if len(p) > 1 && p[0] == '~' && (p[1] == '/' || p[1] == '\\') {
		if home, err := os.UserHomeDir(); err == nil && home != "" {
			return filepath.Join(home, p[2:])
		}
	}
	return p
}

func DirExists(p string) bool {
	if p == "" {
		return false
	}
	info, err := os.Stat(ExpandHome(p))
	return err == nil && info.IsDir()
}

func (c Config) HarnessNames() map[string]bool {
	m := make(map[string]bool, len(c.Harnesses))
	for _, h := range c.Harnesses {
		m[h.Name] = true
		if h.Format == "antigravity" {
			m["antigravity"] = true
		}
		for _, command := range []struct {
			argv []string
			text string
		}{{h.LaunchArgv, h.Launch}, {h.ResumeArgv, h.Resume}} {
			commands, err := shell.ArgvCommands(command.argv)
			if len(command.argv) == 0 {
				commands, err = shell.Commands(command.text)
			}
			if err == nil && len(commands) > 0 {
				argv := commands[len(commands)-1]
				if argv[0] != "" {
					m[filepath.Base(argv[0])] = true
				}
			}
		}
	}
	return m
}
