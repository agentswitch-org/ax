package config

import (
	"fmt"
	"maps"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/BurntSushi/toml"
	"github.com/agentswitch-org/ax/internal/notify"
	"github.com/agentswitch-org/ax/internal/policy"
	"github.com/agentswitch-org/ax/internal/shell"
	"github.com/agentswitch-org/ax/internal/webtheme"
)

const (
	DefaultAXQLMaxResultRows    = 5000
	DefaultAXQLMaxUpdateRows    = 500
	DefaultAXQLMaxPlacementRows = 20

	MaxAllowedAXQLResultRows    = 100000
	MaxAllowedAXQLUpdateRows    = 10000
	MaxAllowedAXQLPlacementRows = 500
)

// AXQLConfig configures the picker worksheet and bounded AXQL execution.
// Zero values use safe defaults.
type AXQLConfig struct {
	Editor           string `toml:"editor"`
	MaxResultRows    int    `toml:"max_result_rows"`
	MaxUpdateRows    int    `toml:"max_update_rows"`
	MaxPlacementRows int    `toml:"max_placement_rows"`
}

func (a AXQLConfig) EffectiveMaxResultRows() int {
	if a.MaxResultRows <= 0 {
		return DefaultAXQLMaxResultRows
	}
	if a.MaxResultRows > MaxAllowedAXQLResultRows {
		return MaxAllowedAXQLResultRows
	}
	return a.MaxResultRows
}

func (a AXQLConfig) EffectiveMaxUpdateRows() int {
	if a.MaxUpdateRows <= 0 {
		return DefaultAXQLMaxUpdateRows
	}
	if a.MaxUpdateRows > MaxAllowedAXQLUpdateRows {
		return MaxAllowedAXQLUpdateRows
	}
	return a.MaxUpdateRows
}

func (a AXQLConfig) EffectiveMaxPlacementRows() int {
	if a.MaxPlacementRows <= 0 {
		return DefaultAXQLMaxPlacementRows
	}
	if a.MaxPlacementRows > MaxAllowedAXQLPlacementRows {
		return MaxAllowedAXQLPlacementRows
	}
	return a.MaxPlacementRows
}

func (a AXQLConfig) Validate() error {
	switch a.Editor {
	case "", "auto", "nvim", "vim", "vi", "nano", "builtin":
	default:
		return fmt.Errorf("axql.editor must be auto, nvim, vim, vi, nano or builtin, got %q", a.Editor)
	}
	if a.MaxResultRows < 0 || a.MaxResultRows > MaxAllowedAXQLResultRows {
		return fmt.Errorf("axql.max_result_rows must be between 0 and %d, got %d", MaxAllowedAXQLResultRows, a.MaxResultRows)
	}
	if a.MaxUpdateRows < 0 || a.MaxUpdateRows > MaxAllowedAXQLUpdateRows {
		return fmt.Errorf("axql.max_update_rows must be between 0 and %d, got %d", MaxAllowedAXQLUpdateRows, a.MaxUpdateRows)
	}
	if a.MaxPlacementRows < 0 || a.MaxPlacementRows > MaxAllowedAXQLPlacementRows {
		return fmt.Errorf("axql.max_placement_rows must be between 0 and %d, got %d", MaxAllowedAXQLPlacementRows, a.MaxPlacementRows)
	}
	return nil
}

// MCPConfig configures capability policy for the `ax mcp` stdio server (`[mcp]`).
type MCPConfig struct {
	ReadOnly bool     `toml:"read_only"`
	Scopes   []string `toml:"scopes"`
}

func (m MCPConfig) EffectiveCapabilities() (policy.Capabilities, error) {
	return policy.FromScopes(m.Scopes, m.ReadOnly)
}

func (m *MCPConfig) Validate() error {
	parsed, err := policy.ParseScopes(m.Scopes)
	if err != nil {
		return fmt.Errorf("mcp.scopes: %w", err)
	}
	if len(m.Scopes) > 0 {
		m.Scopes = parsed
	}
	return nil
}

// PeerPolicyConfig configures capability policy for inbound peer actions
// (`[peer_policy]`).
type PeerPolicyConfig struct {
	ReadOnly             bool     `toml:"read_only"`
	Scopes               []string `toml:"scopes"`
	AllowRemoteLocations *bool    `toml:"allow_remote_locations"`
}

func (p PeerPolicyConfig) AllowRemoteLocationsOn() bool {
	return p.AllowRemoteLocations == nil || *p.AllowRemoteLocations
}

func (p PeerPolicyConfig) EffectiveCapabilities() (policy.Capabilities, error) {
	caps, err := policy.FromScopes(p.Scopes, p.ReadOnly)
	if err != nil {
		return policy.Capabilities{}, err
	}
	if p.AllowRemoteLocations != nil && !*p.AllowRemoteLocations {
		caps = caps.Without(policy.ScopeLocationWrite)
	}
	return caps, nil
}

func (p *PeerPolicyConfig) Validate() error {
	parsed, err := policy.ParseScopes(p.Scopes)
	if err != nil {
		return fmt.Errorf("peer_policy.scopes: %w", err)
	}
	if len(p.Scopes) > 0 {
		p.Scopes = parsed
	}
	return nil
}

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

// BackupLocation configures a named backup destination (local directory,
// file://, s3://, or sftp://) for `ax backup` and the Backup Explorer.
type BackupLocation struct {
	Name      string `toml:"name" json:"name"`
	URI       string `toml:"uri" json:"uri"`
	Region    string `toml:"region,omitempty" json:"region,omitempty"`
	Endpoint  string `toml:"endpoint,omitempty" json:"endpoint,omitempty"`
	PathStyle bool   `toml:"path_style,omitempty" json:"path_style,omitempty"`
	Profile   string `toml:"profile,omitempty" json:"profile,omitempty"`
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

func (a Adapter) Clone() Adapter {
	a.Exec = slices.Clone(a.Exec)
	a.Env = maps.Clone(a.Env)
	if a.Enabled != nil {
		v := *a.Enabled
		a.Enabled = &v
	}
	return a
}

func CloneAdapters(adapters []Adapter) []Adapter {
	if adapters == nil {
		return nil
	}
	out := make([]Adapter, len(adapters))
	for i, a := range adapters {
		out[i] = a.Clone()
	}
	return out
}

// ServerConfig configures the optional `ax serve` HTTP/SSE API and Web Companion.
type ServerConfig struct {
	Listen         string          `toml:"listen"`
	MetricsListen  string          `toml:"metrics_listen"`
	Unix           string          `toml:"unix"`
	LogLevel       string          `toml:"log_level"`
	AllowRemote    bool            `toml:"allow_remote"`
	ReadOnly       bool            `toml:"read_only"`
	Scopes         []string        `toml:"scopes"`
	NoTerminal     bool            `toml:"no_terminal"`
	NoUI           bool            `toml:"no_ui"`
	Poll           string          `toml:"poll"`
	PublicURL      string          `toml:"public_url"`
	TrustedProxies []string        `toml:"trusted_proxies"`
	TrustedOrigins []string        `toml:"trusted_origins"`
	TokenAuth      *bool           `toml:"token_auth"`
	PeerToken      string          `toml:"peer_token"`
	PeerTokenEnv   string          `toml:"peer_token_env"`
	Peers          []ServerPeer    `toml:"peer"`
	Users          []ServerUser    `toml:"user"`
	SSO            ServerSSOConfig `toml:"sso"`
	Theme          string          `toml:"theme"`
}

// TokenAuthOn reports whether bearer/query token authentication is enabled
// (defaults to true unless explicitly set to false).
func (s ServerConfig) TokenAuthOn() bool { return s.TokenAuth == nil || *s.TokenAuth }

type ServerPeer struct {
	Name     string `toml:"name"`
	Token    string `toml:"token"`
	TokenEnv string `toml:"token_env"`
}

// ServerUser defines a local username + PBKDF2-SHA256 password hash entry for
// `ax serve` (`[[server.user]]`).
type ServerUser struct {
	Username     string   `toml:"username"`
	PasswordHash string   `toml:"password_hash"`
	ReadOnly     bool     `toml:"read_only"`
	Scopes       []string `toml:"scopes"`
}

// ServerSSOConfig configures SSO for `ax serve` (`[server.sso]`), supporting
// reverse-proxy trusted headers (such as oauth2-proxy + Entra ID or Tailscale)
// and/or direct OAuth2/OIDC Authorization Code + PKCE callback login.
type ServerSSOConfig struct {
	Label           string              `toml:"label"`
	Header          string              `toml:"header"`
	LoginURL        string              `toml:"login_url"`
	LogoutURL       string              `toml:"logout_url"`
	AllowedUsers    []string            `toml:"allowed_users"`
	ReadOnlyUsers   []string            `toml:"read_only_users"`
	UserScopes      map[string][]string `toml:"user_scopes"`
	IssuerURL       string              `toml:"issuer_url"`
	AuthorizeURL    string              `toml:"authorize_url"`
	TokenURL        string              `toml:"token_url"`
	UserInfoURL     string              `toml:"userinfo_url"`
	ClientID        string              `toml:"client_id"`
	ClientSecret    string              `toml:"client_secret"`
	ClientSecretEnv string              `toml:"client_secret_env"`
	CallbackURL     string              `toml:"callback_url"`
	Scopes          []string            `toml:"scopes"`
}

// HasOIDC reports whether direct OAuth2/OIDC callback login is configured.
func (s ServerSSOConfig) HasOIDC() bool {
	return strings.TrimSpace(s.IssuerURL) != "" ||
		strings.TrimSpace(s.AuthorizeURL) != "" ||
		strings.TrimSpace(s.TokenURL) != "" ||
		strings.TrimSpace(s.ClientID) != ""
}

// HasHeader reports whether reverse-proxy trusted-header SSO is configured.
func (s ServerSSOConfig) HasHeader() bool {
	return strings.TrimSpace(s.Header) != ""
}

type AdvancedConfig struct {
	TagDelegates *bool `toml:"tag_delegates"` // Label explicit ax new --detach --parent launches by default.
}

type Config struct {
	NodeID             string                `toml:"node_id"`          // optional stable unique identifier for this AX host
	LargeSkullFont     bool                  `toml:"large_skull_font"` // opt in only with the generated AX Badge terminal face
	YoloIcon           string                `toml:"yolo_icon"`        // "", "nerd" (U+EF0E), "skull" (U+EE15), "plain" (U+2620+FE0E), or custom monochrome glyph
	PopupVim           *bool                 `toml:"popup_vim"`
	TernNativeChat     *bool                 `toml:"tern_native_chat"`
	MuxBindingHistory  *bool                 `toml:"mux_binding_history"`
	Layout             string                `toml:"layout"`
	DefaultLocation    string                `toml:"default_location"`
	YankSeparator      string                `toml:"yank_separator"`
	Mouse              *bool                 `toml:"mouse"`
	Harnesses          []Harness             `toml:"harness"`
	Adapters           []Adapter             `toml:"adapter"`
	Hosts              []Host                `toml:"host"`
	Backups            []BackupLocation      `toml:"backup"`
	Columns            []string              `toml:"columns"`
	ColumnDefaults     []ColumnDefault       `toml:"column"`
	ColWidths          map[string]int        `toml:"-"`
	Keys               map[string]StringList `toml:"keys"`
	Shell              string                `toml:"shell"`
	Notify             notify.Config         `toml:"notify"`
	AXQL               AXQLConfig            `toml:"axql"`
	Picker             PickerConfig          `toml:"picker"`
	MCP                MCPConfig             `toml:"mcp"`
	PeerPolicy         PeerPolicyConfig      `toml:"peer_policy"`
	Server             ServerConfig          `toml:"server"`
	Advanced           AdvancedConfig        `toml:"advanced"`
	Mux                string                `toml:"mux"`
	Muxes              []string              `toml:"muxes"`
	MuxPrefix          string                `toml:"mux_prefix"`
	MuxGroup           string                `toml:"mux_group"`
	TmuxCloseOnExit    bool                  `toml:"tmux_close_on_exit"`
	MuxCloseOnExit     bool                  `toml:"mux_close_on_exit"`
	Binds              []Bind                `toml:"bind"`
	DefaultHarness     string                `toml:"default_harness"`
	Offline            bool                  `toml:"offline"`
	AutoUpdate         *bool                 `toml:"auto_update"`
	AutoUpdateHosts    []string              `toml:"auto_update_hosts"`
	RequireAttestation bool                  `toml:"require_attestation"`
	AutoStores         *bool                 `toml:"auto_stores"`
}

func (c Config) PopupVimOn() bool { return c.PopupVim == nil || *c.PopupVim }

// TernNativeChatOn reports whether direct local Tern panes use AX's native TSP
// rich chat viewer by default when capability verification succeeds.
func (c Config) TernNativeChatOn() bool { return c.TernNativeChat == nil || *c.TernNativeChat }

func (c Config) TagDelegatesOn() bool {
	return c.Advanced.TagDelegates == nil || *c.Advanced.TagDelegates
}

// AutoUpdateOn reports whether automatic background updates are enabled for
// standalone release installations (defaults to true unless set to false).
func (c Config) AutoUpdateOn() bool { return c.AutoUpdate == nil || *c.AutoUpdate }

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

// BackupByName returns the configured backup location matching name.
func (c Config) BackupByName(name string) (BackupLocation, bool) {
	for _, b := range c.Backups {
		if b.Name == name {
			return b, true
		}
	}
	return BackupLocation{}, false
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
	return Config{Harnesses: defaultHarnesses(), DefaultLocation: "live", YankSeparator: "newline"}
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
	if cfg.YankSeparator != "newline" && cfg.YankSeparator != "comma" {
		return cfg, fmt.Errorf("yank_separator must be newline or comma, got %q", cfg.YankSeparator)
	}
	if err := cfg.AXQL.Validate(); err != nil {
		return cfg, err
	}
	if err := cfg.Picker.Validate(cfg.AXQL); err != nil {
		return cfg, err
	}
	if err := cfg.MCP.Validate(); err != nil {
		return cfg, err
	}
	if err := cfg.PeerPolicy.Validate(); err != nil {
		return cfg, err
	}
	if err := cfg.Server.ValidateScopes(); err != nil {
		return cfg, err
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
		if a.IsEnabled() && a.Kind == "mux" && a.Name == "rex" {
			return cfg, fmt.Errorf(`Client adapter "rex" conflicts with built-in Rex; rename the external adapter and its references in mux or muxes, or disable it to use built-in Rex`)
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
	seenBackups := map[string]bool{}
	for i := range cfg.Backups {
		b := &cfg.Backups[i]
		trimAll(&b.Name, &b.URI, &b.Region, &b.Endpoint, &b.Profile)
		if b.Name == "" {
			return cfg, fmt.Errorf("backup entry must have a non-empty name")
		}
		if b.URI == "" {
			return cfg, fmt.Errorf("backup %q must specify a non-empty uri", b.Name)
		}
		if seenBackups[b.Name] {
			return cfg, fmt.Errorf("duplicate backup location %q", b.Name)
		}
		seenBackups[b.Name] = true
		if !strings.Contains(b.URI, "://") {
			b.URI = ExpandHome(b.URI)
		}
	}
	if len(cfg.Muxes) > 0 {
		cleaned := make([]string, 0, len(cfg.Muxes))
		for _, m := range cfg.Muxes {
			m = strings.TrimSpace(m)
			if m == "" || slices.Contains(cleaned, m) {
				continue
			}
			cleaned = append(cleaned, m)
		}
		cfg.Muxes = cleaned
	}
	ResolveStores(&cfg, userStores)
	return cfg, nil
}

func trimAll(fields ...*string) {
	for _, f := range fields {
		*f = strings.TrimSpace(*f)
	}
}

func isHTTPURL(raw string, forbidPath bool) bool {
	u, err := url.Parse(raw)
	return err == nil && (u.Scheme == "http" || u.Scheme == "https") && u.Host != "" && (!forbidPath || u.Path == "")
}

// ValidateScopes validates all configured AX capability scope lists on
// [server], [[server.user]], and [server.sso.user_scopes] (leaving OIDC
// [server.sso].scopes untouched).
func (s *ServerConfig) ValidateScopes() error {
	if parsed, err := policy.ParseScopes(s.Scopes); err != nil {
		return fmt.Errorf("server.scopes: %w", err)
	} else if len(s.Scopes) > 0 {
		s.Scopes = parsed
	}
	for i := range s.Users {
		u := &s.Users[i]
		if parsed, err := policy.ParseScopes(u.Scopes); err != nil {
			label := fmt.Sprintf("server.user[%d].scopes", i)
			if name := strings.TrimSpace(u.Username); name != "" {
				label = fmt.Sprintf("server.user %q scopes", name)
			}
			return fmt.Errorf("%s: %w", label, err)
		} else if len(u.Scopes) > 0 {
			u.Scopes = parsed
		}
	}
	if len(s.SSO.UserScopes) > 0 {
		for _, user := range slices.Sorted(maps.Keys(s.SSO.UserScopes)) {
			if strings.TrimSpace(user) == "" {
				return fmt.Errorf("server.sso.user_scopes must not contain an empty user key")
			}
			scopes := s.SSO.UserScopes[user]
			parsed, err := policy.ParseScopes(scopes)
			if err != nil {
				return fmt.Errorf("server.sso.user_scopes[%q]: %w", user, err)
			}
			if len(scopes) > 0 {
				s.SSO.UserScopes[user] = parsed
			}
		}
	}
	return nil
}

// Validate validates the optional [server] configuration block. It is invoked
// by `ax serve` so typos in optional server settings never block ordinary CLI
// or TUI commands.
func (s *ServerConfig) Validate() error {
	if err := s.ValidateScopes(); err != nil {
		return err
	}
	trimAll(&s.Listen, &s.MetricsListen, &s.Unix, &s.LogLevel, &s.Poll, &s.PublicURL, &s.PeerToken, &s.PeerTokenEnv, &s.Theme)
	s.LogLevel = strings.ToLower(s.LogLevel)
	s.PublicURL = strings.TrimRight(s.PublicURL, "/")
	s.Theme = strings.ToLower(s.Theme)
	switch s.LogLevel {
	case "", "error", "info", "debug":
	default:
		return fmt.Errorf("server.log_level must be one of \"error\", \"info\", \"debug\", got %q", s.LogLevel)
	}
	if s.MetricsListen != "" {
		effectiveListen := s.Listen
		if effectiveListen == "" && s.Unix == "" {
			effectiveListen = "127.0.0.1:7742"
		}
		if s.MetricsListen == effectiveListen {
			return fmt.Errorf("server.metrics_listen %q must differ from server.listen", s.MetricsListen)
		}
	}
	if s.Poll != "" {
		d, err := time.ParseDuration(s.Poll)
		if err != nil || d <= 0 {
			return fmt.Errorf("server.poll must be a positive duration, got %q", s.Poll)
		}
	}
	if s.PublicURL != "" && !isHTTPURL(s.PublicURL, false) {
		return fmt.Errorf("server.public_url must be a valid http(s) URL, got %q", s.PublicURL)
	}
	for i, raw := range s.TrustedProxies {
		entry := strings.TrimSpace(raw)
		if entry == "" {
			return fmt.Errorf("server.trusted_proxies[%d] must not be empty", i)
		}
		if _, err := netip.ParsePrefix(entry); err != nil {
			if _, err2 := netip.ParseAddr(entry); err2 != nil {
				return fmt.Errorf("server.trusted_proxies[%d] must be an IP or CIDR, got %q", i, raw)
			}
		}
		s.TrustedProxies[i] = entry
	}
	for i, raw := range s.TrustedOrigins {
		origin := strings.TrimRight(strings.TrimSpace(raw), "/")
		if !isHTTPURL(origin, true) {
			return fmt.Errorf("server.trusted_origins[%d] must be an origin like https://host, got %q", i, raw)
		}
		s.TrustedOrigins[i] = origin
	}
	if s.PeerTokenEnv != "" && !isValidEnvName(s.PeerTokenEnv) {
		return fmt.Errorf("server.peer_token_env has invalid env name %q", s.PeerTokenEnv)
	}
	seenPeers := map[string]bool{}
	for i := range s.Peers {
		p := &s.Peers[i]
		trimAll(&p.Name, &p.Token, &p.TokenEnv)
		if p.Name == "" || len(p.Name) > 64 || strings.EqualFold(p.Name, "local") || strings.HasPrefix(p.Name, "-") || strings.ContainsAny(p.Name, "/\\\x00\r\n\t ") {
			return fmt.Errorf("server.peer[%d] has invalid name %q", i, p.Name)
		}
		if p.Token == "" && p.TokenEnv == "" {
			return fmt.Errorf("server.peer %q must specify token or token_env", p.Name)
		}
		if p.Token != "" && p.TokenEnv != "" {
			return fmt.Errorf("server.peer %q must not specify both token and token_env", p.Name)
		}
		if p.TokenEnv != "" && !isValidEnvName(p.TokenEnv) {
			return fmt.Errorf("server.peer %q has invalid token_env %q", p.Name, p.TokenEnv)
		}
		key := strings.ToLower(p.Name)
		if seenPeers[key] {
			return fmt.Errorf("duplicate server.peer %q", p.Name)
		}
		seenPeers[key] = true
	}
	seenUsers := map[string]bool{}
	for i := range s.Users {
		u := &s.Users[i]
		trimAll(&u.Username, &u.PasswordHash)
		if u.Username == "" {
			return fmt.Errorf("server.user[%d] must have a non-empty username", i)
		}
		if u.PasswordHash == "" {
			return fmt.Errorf("server.user %q must have a non-empty password_hash", u.Username)
		}
		key := strings.ToLower(u.Username)
		if seenUsers[key] {
			return fmt.Errorf("duplicate server.user %q", u.Username)
		}
		seenUsers[key] = true
	}
	sso := &s.SSO
	trimAll(&sso.Label, &sso.Header, &sso.LoginURL, &sso.LogoutURL, &sso.IssuerURL, &sso.AuthorizeURL, &sso.TokenURL, &sso.UserInfoURL, &sso.ClientID, &sso.ClientSecret, &sso.ClientSecretEnv, &sso.CallbackURL)
	sso.IssuerURL = strings.TrimRight(sso.IssuerURL, "/")
	if sso.HasHeader() && len(s.TrustedProxies) == 0 {
		return fmt.Errorf("server.sso.header requires explicit server.trusted_proxies CIDRs/IPs")
	}
	for _, pair := range [][2]string{{"login_url", sso.LoginURL}, {"logout_url", sso.LogoutURL}} {
		if pair[1] != "" && !isSafeAuthRedirectURL(pair[1]) {
			return fmt.Errorf("server.sso.%s must be a safe relative path or http(s) URL, got %q", pair[0], pair[1])
		}
	}
	if sso.HasOIDC() {
		if sso.ClientID == "" {
			return fmt.Errorf("server.sso requires client_id when OIDC/OAuth2 is configured")
		}
		if sso.IssuerURL == "" && (sso.AuthorizeURL == "" || sso.TokenURL == "") {
			return fmt.Errorf("server.sso requires issuer_url or both authorize_url and token_url")
		}
		for _, pair := range [][2]string{
			{"issuer_url", sso.IssuerURL}, {"authorize_url", sso.AuthorizeURL},
			{"token_url", sso.TokenURL}, {"userinfo_url", sso.UserInfoURL}, {"callback_url", sso.CallbackURL},
		} {
			if pair[1] != "" && !isSecureOrLoopbackURL(pair[1]) {
				return fmt.Errorf("server.sso.%s must be an https:// URL (or loopback http:// for local dev), got %q", pair[0], pair[1])
			}
		}
	}
	if s.Theme != "" && !webtheme.ValidProfileID(s.Theme) {
		return fmt.Errorf("server.theme must be a valid theme profile id, got %q", s.Theme)
	}
	return nil
}

func isValidEnvName(name string) bool {
	if name == "" {
		return false
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		isLetter := (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || c == '_'
		isDigit := c >= '0' && c <= '9'
		if !isLetter && (i == 0 || !isDigit) {
			return false
		}
	}
	return true
}

func isSafeAuthRedirectURL(raw string) bool {
	if strings.ContainsAny(raw, "\r\n\x00") {
		return false
	}
	if strings.HasPrefix(raw, "/") && !strings.HasPrefix(raw, "//") && !strings.HasPrefix(raw, "/\\") {
		return true
	}
	return isHTTPURL(raw, false)
}

func isSecureOrLoopbackURL(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return false
	}
	if u.Scheme == "https" {
		return true
	}
	if u.Scheme != "http" {
		return false
	}
	host := strings.ToLower(u.Hostname())
	if host == "localhost" {
		return true
	}
	addr, err := netip.ParseAddr(host)
	return err == nil && addr.IsLoopback()
}

func ExpandHome(p string) string {
	if p != "~" && !(len(p) > 1 && p[0] == '~' && (p[1] == '/' || p[1] == '\\')) {
		return p
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return p
	}
	if p == "~" {
		return home
	}
	return filepath.Join(home, p[2:])
}

func DirExists(p string) bool {
	if p == "" || strings.ContainsAny(p, "\x00\r\n") {
		return false
	}
	info, err := os.Stat(filepath.Clean(ExpandHome(p)))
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
