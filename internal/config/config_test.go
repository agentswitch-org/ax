package config

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/agentswitch-org/ax/internal/notify"
	"github.com/agentswitch-org/ax/internal/policy"
)

func TestLoadRejectsInvalidStringLists(t *testing.T) {
	for _, field := range []string{"glob", "db", "quit"} {
		for _, value := range []string{"false", "42", `['valid', 42]`, `['valid', ['nested']]`} {
			t.Run(field+"/"+value, func(t *testing.T) {
				section := "[[harness]]\nname = 'fixture'"
				if field == "quit" {
					section = "[keys]"
				}
				path := filepath.Join(t.TempDir(), "config.toml")
				data := fmt.Sprintf("auto_stores=false\n%s\n%s = %s\n", section, field, value)
				if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
					t.Fatal(err)
				}
				t.Setenv("AX_CONFIG", path)
				if _, err := Load(); err == nil || !strings.Contains(err.Error(), "string") {
					t.Fatalf("invalid %s=%s: want string-type error, got %v", field, value, err)
				}
			})
		}
	}
}

func TestLoadArgsOnlyOverrideKeepsBuiltin(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(path, []byte(`
[[harness]]
name = "claude"
args = "--dangerously-skip-permissions"
`), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AX_CONFIG", path)

	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	var claude *Harness
	for i := range cfg.Harnesses {
		if cfg.Harnesses[i].Name == "claude" {
			claude = &cfg.Harnesses[i]
		}
	}
	if claude == nil {
		t.Fatal("claude harness missing")
	}
	if claude.Args != "--dangerously-skip-permissions" {
		t.Fatalf("args = %q", claude.Args)
	}
	if len(claude.Glob) == 0 || claude.Resume == "" || !strings.Contains(claude.Launch, "{newid}") {
		t.Fatalf("built-in fields lost: glob=%q resume=%q launch=%q", strings.Join(claude.Glob, ","), claude.Resume, claude.Launch)
	}
}

func TestHarnessNamesResolveConfiguredExecutables(t *testing.T) {
	cfg := Config{Harnesses: []Harness{
		{Name: "custom", Resume: `cd {dir} && '/tools/custom harness' --session {id}`},
		{Name: "wrapped", LaunchArgv: []string{"sh", "-c", `exec /tools/native-cli "$@"`}},
	}}
	names := cfg.HarnessNames()
	for _, name := range []string{"custom", "wrapped", "custom harness", "native-cli"} {
		if !names[name] {
			t.Errorf("configured executable %q missing: %v", name, names)
		}
	}
	for _, name := range []string{"cd", "sh", "exec"} {
		if names[name] {
			t.Errorf("shell command %q identified as a harness", name)
		}
	}
}

func TestCodexAndPiBuiltinTemplates(t *testing.T) {
	byName := map[string]Harness{}
	for _, h := range Default().Harnesses {
		byName[h.Name] = h
	}

	codex := byName["codex"]
	for _, h := range Default().Harnesses {
		for _, cmd := range []string{h.Resume, h.Launch, strings.Join(h.ResumeArgv, " "), strings.Join(h.LaunchArgv, " ")} {
			for _, flag := range []string{"--approve", "approval_policy", "danger-full-access", "--dangerously"} {
				if strings.Contains(cmd, flag) {
					t.Fatalf("interactive default changes native policy: %s", cmd)
				}
			}
		}
		if len(h.ResumeArgv) == 0 || len(h.LaunchArgv) == 0 {
			t.Fatalf("missing native argv for %s", h.Name)
		}
	}
	if !strings.Contains(codex.Resume, "codex resume {id}") {
		t.Fatalf("codex resume must address the session by id: %q", codex.Resume)
	}

	pi := byName["pi"]
	if !strings.Contains(pi.Launch, "--session-id {newid}") || !strings.Contains(pi.Resume, "--session {transcript}") {
		t.Fatalf("pi native session addressing drifted: %+v", pi)
	}
	if len(pi.Glob) != 1 || pi.Glob[0] != "~/.pi/agent/sessions/*/*.jsonl" {
		t.Fatalf("pi glob drifted from the on-disk flat layout: %q", pi.Glob)
	}

	if !strings.Contains(pi.IDRe, "?P<id>") {
		t.Fatalf("pi IDRe lost its id capture group: %q", pi.IDRe)
	}
	if len(codex.Glob) != 1 || codex.Glob[0] != "~/.codex/sessions/*/*/*/rollout-*.jsonl" || !strings.Contains(codex.IDRe, "?P<id>") {
		t.Fatalf("codex glob/IDRe drifted: glob=%q idre=%q", codex.Glob, codex.IDRe)
	}

	claude := byName["claude"]
	if strings.Contains(claude.Launch, "danger-full-access") || strings.Contains(claude.Launch, "--approve") {
		t.Fatalf("claude launch must stay unchanged: %q", claude.Launch)
	}
	agy := byName["agy"]
	if agy.Format != "antigravity" || strings.Join(agy.ResumeArgv, " ") != "agy --conversation {id}" || strings.Join(agy.LaunchArgv, " ") != "agy" || len(agy.DB) != 1 || agy.DB[0] != "~/.gemini/antigravity-cli/conversation_summaries.db" {
		t.Fatalf("Antigravity native defaults = %+v", agy)
	}
}

func TestTernNativeChatConfigDefaultAndOptOut(t *testing.T) {
	if !Default().TernNativeChatOn() {
		t.Fatal("default tern_native_chat must be enabled")
	}
	path := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(path, []byte("tern_native_chat = false\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AX_CONFIG", path)
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.TernNativeChatOn() {
		t.Fatal("tern_native_chat = false should disable native Tern chat")
	}
}

func TestNotifyStringFormParse(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(path, []byte(`notify = "bell"`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AX_CONFIG", path)
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Notify.Attention != "bell" {
		t.Fatalf("Attention = %q, want bell", cfg.Notify.Attention)
	}
	if cfg.Notify.Events != nil {
		t.Fatalf("Events should be nil in string form: %v", cfg.Notify.Events)
	}
}

func TestNotifyTableFormParse(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(path, []byte(`
[notify]
run-success = "ax send {group} done"
needs-you   = "bell"
`), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AX_CONFIG", path)
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Notify.Attention != "" {
		t.Fatalf("Attention should be empty in table form: %q", cfg.Notify.Attention)
	}
	want := map[string]string{
		notify.RunSuccess: "ax send {group} done",
		notify.NeedsYou:   "bell",
	}
	for k, v := range want {
		if cfg.Notify.Events[k] != v {
			t.Fatalf("Events[%q] = %q, want %q", k, cfg.Notify.Events[k], v)
		}
	}
}

func TestBindTableParse(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(path, []byte(`
[[bind]]
key = "e"
run = "${EDITOR:-vi} {transcript}"

[[bind]]
key  = "b"
run  = "${EDITOR:-vi} {file}"
file = "~/notes/backlog.md"
`), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AX_CONFIG", path)
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Binds) != 2 {
		t.Fatalf("Binds = %v, want 2 entries", cfg.Binds)
	}
	if cfg.Binds[0].Key != "e" || cfg.Binds[0].Run != "${EDITOR:-vi} {transcript}" {
		t.Fatalf("Binds[0] = %+v", cfg.Binds[0])
	}
	if cfg.Binds[1].File != "~/notes/backlog.md" {
		t.Fatalf("Binds[1].File = %q", cfg.Binds[1].File)
	}
}

func TestMuxPrefixLoad(t *testing.T) {
	t.Setenv("AX_CONFIG", filepath.Join(t.TempDir(), "missing.toml"))
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.MuxPrefix != "" {
		t.Fatalf("default MuxPrefix should be empty, got %q", cfg.MuxPrefix)
	}

	path := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(path, []byte(`mux_prefix = "off"`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AX_CONFIG", path)
	cfg, err = Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.MuxPrefix != "off" {
		t.Fatalf("MuxPrefix = %q, want off", cfg.MuxPrefix)
	}
}

func TestMuxGroupLoad(t *testing.T) {
	t.Setenv("AX_CONFIG", filepath.Join(t.TempDir(), "missing.toml"))
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.MuxGroup != "" {
		t.Fatalf("default MuxGroup should be empty, got %q", cfg.MuxGroup)
	}

	path := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(path, []byte(`mux_group = "project"`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AX_CONFIG", path)
	cfg, err = Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.MuxGroup != "project" {
		t.Fatalf("MuxGroup = %q, want project", cfg.MuxGroup)
	}
}

func TestLoadExplicitBlankHarnessOverrideClearsBuiltin(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(path, []byte(`
[[harness]]
name = "claude"
waiting_re = ""
skip_permissions = ""
`), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AX_CONFIG", path)

	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	var claude *Harness
	for i := range cfg.Harnesses {
		if cfg.Harnesses[i].Name == "claude" {
			claude = &cfg.Harnesses[i]
		}
	}
	if claude == nil {
		t.Fatal("claude harness missing")
	}
	if claude.WaitingRe != "" || claude.SkipPermissions != "" {
		t.Fatalf("explicit blank harness fields must clear built-ins, got waiting=%q skip=%q", claude.WaitingRe, claude.SkipPermissions)
	}
}

func TestLoadColumnDefaults(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(path, []byte(`
[[column]]
key = "title"
width = 60

[[column]]
key = "tokens"
visible = false
`), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AX_CONFIG", path)
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.ColumnDefaults) != 2 {
		t.Fatalf("ColumnDefaults = %+v, want 2 entries", cfg.ColumnDefaults)
	}
	if cfg.ColumnDefaults[0].Key != "title" || cfg.ColumnDefaults[0].Width != 60 {
		t.Fatalf("first column default = %+v, want title/60", cfg.ColumnDefaults[0])
	}
	if cfg.ColumnDefaults[0].Visible != nil {
		t.Fatalf("title visible should be unset, got %v", *cfg.ColumnDefaults[0].Visible)
	}
	if cfg.ColumnDefaults[1].Key != "tokens" || cfg.ColumnDefaults[1].Visible == nil || *cfg.ColumnDefaults[1].Visible {
		t.Fatalf("second column default = %+v, want tokens/visible=false", cfg.ColumnDefaults[1])
	}
}

func TestLoadGlobListAndAutoStores(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(path, []byte(`
auto_stores = false
[[harness]]
name = "claude"
glob = ["/one/*.jsonl", "/two/*.jsonl"]
`), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AX_CONFIG", path)
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.AutoStoresOn() {
		t.Fatal("auto_stores=false did not take")
	}
	var claude *Harness
	for i := range cfg.Harnesses {
		if cfg.Harnesses[i].Name == "claude" {
			claude = &cfg.Harnesses[i]
		}
	}
	if claude == nil {
		t.Fatal("claude harness missing")
	}
	if len(claude.Glob) != 2 || claude.Glob[0] != "/one/*.jsonl" || claude.Glob[1] != "/two/*.jsonl" {
		t.Fatalf("glob list not decoded: %#v", claude.Glob)
	}
	st := claude.EffectiveStores()
	if len(st) != 2 || st[0].Glob != "/one/*.jsonl" || !st[0].Primary {
		t.Fatalf("stores wrong (env leaked or list dropped): %+v", st)
	}
}

func TestHarnessCommandOverrides(t *testing.T) {
	for _, tc := range []struct {
		body     string
		wantArgv bool
	}{
		{"resume='custom --resume {id}'", false},
		{"resume_argv=['custom','--resume','{id}']", true},
		{"args='--custom'", true},
	} {
		path := filepath.Join(t.TempDir(), "config.toml")
		if err := os.WriteFile(path, []byte("auto_stores=false\n[[harness]]\nname='codex'\n"+tc.body+"\n"), 0600); err != nil {
			t.Fatal(err)
		}
		t.Setenv("AX_CONFIG", path)
		cfg, err := Load()
		if err != nil {
			t.Fatal(err)
		}
		var h Harness
		for _, candidate := range cfg.Harnesses {
			if candidate.Name == "codex" {
				h = candidate
			}
		}
		if (len(h.ResumeArgv) > 0) != tc.wantArgv {
			t.Fatalf("%s: %+v", tc.body, h)
		}

	}
}

func TestHarnessNamesIncludeNativeExecutables(t *testing.T) {
	names := Default().HarnessNames()
	if !names["antigravity"] || !names["agy"] || !names["codex"] {
		t.Fatalf("native harness names = %v", names)
	}
}

func TestLoadServerConfigAndValidation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	raw := `
auto_stores = false

[server]
listen = "0.0.0.0:7742"
allow_remote = true
read_only = false
poll = "2s"
public_url = "https://ax.example.com/"
trusted_proxies = ["127.0.0.1/32", "10.0.0.5", "100.64.0.0/10"]
trusted_origins = ["https://ax.example.com/"]
token_auth = false

[[server.user]]
username = "alice"
password_hash = "pbkdf2-sha256$210000$c2FsdHNhbHQ$aGFzaGhhc2hoYXNoaGFzaA"
read_only = false

[[server.user]]
username = "viewer"
password_hash = "pbkdf2-sha256$210000$c2FsdHNhbHQ$aGFzaGhhc2hoYXNoaGFzaA"
read_only = true

[server.sso]
label = "Entra SSO"
header = "X-Auth-Request-Email"
login_url = "/oauth2/start?rd=/"
logout_url = "/oauth2/sign_out"
issuer_url = "https://login.microsoftonline.com/tenant/v2.0/"
client_id = "app-client-id"
client_secret_env = "AX_SSO_SECRET"
allowed_users = ["alice@example.com"]
read_only_users = ["viewer@example.com"]
`
	if err := os.WriteFile(path, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AX_CONFIG", path)
	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if err := cfg.Server.Validate(); err != nil {
		t.Fatalf("Server.Validate() error = %v", err)
	}
	sc := cfg.Server
	if sc.Listen != "0.0.0.0:7742" || !sc.AllowRemote || sc.TokenAuthOn() {
		t.Fatalf("unexpected server basics: %+v", sc)
	}
	if sc.PublicURL != "https://ax.example.com" {
		t.Fatalf("public_url trailing slash not trimmed: %q", sc.PublicURL)
	}
	if len(sc.TrustedProxies) != 3 || len(sc.TrustedOrigins) != 1 || sc.TrustedOrigins[0] != "https://ax.example.com" {
		t.Fatalf("unexpected proxy/origin lists: %+v %+v", sc.TrustedProxies, sc.TrustedOrigins)
	}
	if len(sc.Users) != 2 || sc.Users[0].Username != "alice" || !sc.Users[1].ReadOnly {
		t.Fatalf("unexpected server users: %+v", sc.Users)
	}
	if !sc.SSO.HasHeader() || !sc.SSO.HasOIDC() || sc.SSO.IssuerURL != "https://login.microsoftonline.com/tenant/v2.0" {
		t.Fatalf("unexpected server SSO: %+v", sc.SSO)
	}

	for name, bad := range map[string]string{
		"bad_poll":          "[server]\npoll = 'nope'\n",
		"bad_public_url":    "[server]\npublic_url = 'ftp://ax.local'\n",
		"bad_proxy":         "[server]\ntrusted_proxies = ['not-an-ip']\n",
		"bad_origin":        "[server]\ntrusted_origins = ['https://ax.local/path']\n",
		"dup_user":          "[[server.user]]\nusername='a'\npassword_hash='h'\n[[server.user]]\nusername='A'\npassword_hash='h'\n",
		"header_no_proxies": "[server.sso]\nheader = 'X-Auth-Request-Email'\n",
		"bad_login_url":     "[server]\ntrusted_proxies=['127.0.0.1/32']\n[server.sso]\nheader='X-User'\nlogin_url='javascript:alert(1)'\n",
		"oidc_http_remote":  "[server.sso]\nissuer_url='http://idp.example.com'\nclient_id='abc'\n",
		"oidc_no_client":    "[server.sso]\nissuer_url = 'https://idp.example.com'\n",
		"oidc_no_endpoint":  "[server.sso]\nclient_id = 'abc'\n",
	} {
		t.Run(name, func(t *testing.T) {
			p := filepath.Join(t.TempDir(), "config.toml")
			if err := os.WriteFile(p, []byte("auto_stores=false\n"+bad), 0o600); err != nil {
				t.Fatal(err)
			}
			t.Setenv("AX_CONFIG", p)
			cfg, err := Load()
			if err != nil {
				t.Fatalf("case %s: ordinary Load() must not fail on invalid [server]: %v", name, err)
			}
			if err := cfg.Server.Validate(); err == nil {
				t.Fatalf("case %s: expected Server.Validate() error, got nil", name)
			}
		})
	}
}

func TestAutoUpdateConfigDefaultsAndOverrides(t *testing.T) {
	if !Default().AutoUpdateOn() {
		t.Fatal("default AutoUpdateOn() = false, want true")
	}
	p := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(p, []byte("auto_stores=false\nauto_update = false\nrequire_attestation = true\nauto_update_hosts = [\"lab\"]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AX_CONFIG", p)
	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if cfg.AutoUpdateOn() || !cfg.RequireAttestation || len(cfg.AutoUpdateHosts) != 1 || cfg.AutoUpdateHosts[0] != "lab" {
		t.Fatalf("unexpected update config: auto=%v attest=%v hosts=%v", cfg.AutoUpdateOn(), cfg.RequireAttestation, cfg.AutoUpdateHosts)
	}
}

func TestLoadPolicyAndAXQLBoundsConfig(t *testing.T) {
	// Defaults on empty config.
	def := Default()
	if def.AXQL.EffectiveMaxResultRows() != 5000 || def.AXQL.EffectiveMaxUpdateRows() != 500 || def.AXQL.EffectiveMaxPlacementRows() != 20 {
		t.Fatalf("unexpected AXQL defaults: %+v", def.AXQL)
	}
	if !def.PeerPolicy.AllowRemoteLocationsOn() {
		t.Fatal("default PeerPolicy.AllowRemoteLocationsOn() = false, want true")
	}
	if caps, err := def.PeerPolicy.EffectiveCapabilities(); err != nil || caps != policy.All() {
		t.Fatalf("default PeerPolicy.EffectiveCapabilities() = (%v, %v), want All", caps.Scopes(), err)
	}

	// Valid round-trip for [axql], [mcp], [peer_policy], and [server] scopes.
	p := filepath.Join(t.TempDir(), "config.toml")
	raw := `
auto_stores = false

[axql]
editor = "builtin"
max_result_rows = 12000
max_update_rows = 250
max_placement_rows = 35

[mcp]
read_only = false
scopes = ["batch:write", "metadata:write", "READ"]

[peer_policy]
read_only = false
scopes = ["metadata:write", "location:write"]
allow_remote_locations = false

[server]
scopes = ["*"]

[[server.user]]
username = "ops"
password_hash = "pbkdf2-sha256$210000$c2FsdHNhbHQ$aGFzaGhhc2hoYXNoaGFzaA"
scopes = ["metadata:write", "batch:write"]

[server.sso]
issuer_url = "https://idp.example.com"
client_id = "cid"
scopes = ["openid", "profile", "email"]

[server.sso.user_scopes]
"alice@example.com" = ["read", "metadata:write"]
`
	if err := os.WriteFile(p, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AX_CONFIG", p)
	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if cfg.AXQL.Editor != "builtin" || cfg.AXQL.EffectiveMaxResultRows() != 12000 || cfg.AXQL.EffectiveMaxUpdateRows() != 250 || cfg.AXQL.EffectiveMaxPlacementRows() != 35 {
		t.Fatalf("unexpected AXQL bounds: %+v", cfg.AXQL)
	}
	if !slices.Equal(cfg.MCP.Scopes, []string{policy.ScopeRead, policy.ScopeMetadataWrite, policy.ScopeBatchWrite}) {
		t.Fatalf("MCP.Scopes = %v", cfg.MCP.Scopes)
	}
	if cfg.PeerPolicy.AllowRemoteLocationsOn() {
		t.Fatal("PeerPolicy.AllowRemoteLocationsOn() = true, want false")
	}
	peerCaps, err := cfg.PeerPolicy.EffectiveCapabilities()
	if err != nil {
		t.Fatalf("PeerPolicy.EffectiveCapabilities() error = %v", err)
	}
	if peerCaps.Has(policy.ScopeLocationWrite) || !peerCaps.Has(policy.ScopeMetadataWrite) || !peerCaps.Has(policy.ScopeRead) {
		t.Fatalf("PeerPolicy.EffectiveCapabilities() = %v", peerCaps.Scopes())
	}
	if !slices.Equal(cfg.Server.Scopes, policy.AllScopes()) {
		t.Fatalf("Server.Scopes = %v", cfg.Server.Scopes)
	}
	if len(cfg.Server.Users) != 1 || !slices.Equal(cfg.Server.Users[0].Scopes, []string{policy.ScopeMetadataWrite, policy.ScopeBatchWrite}) {
		t.Fatalf("Server.Users scopes = %+v", cfg.Server.Users)
	}
	// OIDC scopes must NOT be rewritten or rejected by capability validation.
	if !slices.Equal(cfg.Server.SSO.Scopes, []string{"openid", "profile", "email"}) {
		t.Fatalf("Server.SSO.Scopes (OIDC) changed: %v", cfg.Server.SSO.Scopes)
	}
	if !slices.Equal(cfg.Server.SSO.UserScopes["alice@example.com"], []string{policy.ScopeRead, policy.ScopeMetadataWrite}) {
		t.Fatalf("Server.SSO.UserScopes = %v", cfg.Server.SSO.UserScopes)
	}
	if err := cfg.Server.Validate(); err != nil {
		t.Fatalf("Server.Validate() error = %v", err)
	}

	// PeerPolicy EffectiveCapabilities edge cases.
	roPeer := PeerPolicyConfig{ReadOnly: true, Scopes: []string{policy.ScopeMetadataWrite, policy.ScopeLocationWrite}}
	if caps, err := roPeer.EffectiveCapabilities(); err != nil || caps != policy.ReadOnly() {
		t.Fatalf("read_only PeerPolicy.EffectiveCapabilities() = (%v, %v), want ReadOnly", caps.Scopes(), err)
	}
	noLocPeer := PeerPolicyConfig{AllowRemoteLocations: new(false)}
	if caps, err := noLocPeer.EffectiveCapabilities(); err != nil || caps.Has(policy.ScopeLocationWrite) || !caps.Has(policy.ScopeMetadataWrite) || !caps.Has(policy.ScopeBatchWrite) {
		t.Fatalf("allow_remote_locations=false default PeerPolicy = (%v, %v)", caps.Scopes(), err)
	}
}

func TestAXQLEditorChoices(t *testing.T) {
	for _, name := range []string{"", "auto", "nvim", "vim", "vi", "nano", "builtin"} {
		if err := (AXQLConfig{Editor: name}).Validate(); err != nil {
			t.Errorf("editor %q: %v", name, err)
		}
	}
}

func TestLoadRejectsInvalidPolicyAndAXQLBounds(t *testing.T) {
	badCases := map[string]string{
		"axql_editor":        "[axql]\neditor = 'vim -c foo'\n",
		"axql_neg_result":    "[axql]\nmax_result_rows = -1\n",
		"axql_huge_result":   "[axql]\nmax_result_rows = 100001\n",
		"axql_neg_update":    "[axql]\nmax_update_rows = -1\n",
		"axql_huge_update":   "[axql]\nmax_update_rows = 10001\n",
		"axql_neg_place":     "[axql]\nmax_placement_rows = -1\n",
		"axql_huge_place":    "[axql]\nmax_placement_rows = 501\n",
		"mcp_bad_scope":      "[mcp]\nscopes = ['read', 'bogus']\n",
		"mcp_empty_scope":    "[mcp]\nscopes = ['']\n",
		"peer_bad_scope":     "[peer_policy]\nscopes = ['typo']\n",
		"server_bad_scope":   "[server]\nscopes = ['unknown:write']\n",
		"user_bad_scope":     "[[server.user]]\nusername='a'\npassword_hash='h'\nscopes=['bad']\n",
		"sso_user_bad_scope": "[server.sso.user_scopes]\n'a@example.com' = ['not-a-scope']\n",
		"sso_empty_user_key": "[server.sso.user_scopes]\n' ' = ['read']\n",
	}
	for name, body := range badCases {
		t.Run(name, func(t *testing.T) {
			p := filepath.Join(t.TempDir(), "config.toml")
			if err := os.WriteFile(p, []byte("auto_stores=false\n"+body), 0o600); err != nil {
				t.Fatal(err)
			}
			t.Setenv("AX_CONFIG", p)
			if _, err := Load(); err == nil {
				t.Fatalf("case %s: Load() succeeded, want validation error", name)
			}
		})
	}
}

func TestLoadTranscriptReadScopeValidationAndCapabilities(t *testing.T) {
	p := filepath.Join(t.TempDir(), "config.toml")
	raw := `
auto_stores = false

[mcp]
read_only = false
scopes = ["TRANSCRIPT:READ"]

[peer_policy]
read_only = false
scopes = ["read"]

[server]
scopes = ["read", "transcript:read"]

[[server.user]]
username = "reader"
password_hash = "pbkdf2-sha256$210000$c2FsdHNhbHQ$aGFzaGhhc2hoYXNoaGFzaA"
scopes = ["transcript:read"]

[server.sso.user_scopes]
"reader@example.com" = ["TRANSCRIPT:READ", "read"]
`
	if err := os.WriteFile(p, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AX_CONFIG", p)
	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if !slices.Equal(cfg.MCP.Scopes, []string{policy.ScopeTranscriptRead}) {
		t.Fatalf("MCP.Scopes = %v", cfg.MCP.Scopes)
	}
	mcpCaps, err := cfg.MCP.EffectiveCapabilities()
	if err != nil {
		t.Fatalf("MCP.EffectiveCapabilities() error = %v", err)
	}
	if !mcpCaps.Has(policy.ScopeRead) || !mcpCaps.Has(policy.ScopeTranscriptRead) || mcpCaps.AllowWrite() || !mcpCaps.ReadOnly() || mcpCaps.AllowAXQLWrite() {
		t.Fatalf("MCP transcript-only caps unexpected: %v allowWrite=%v", mcpCaps.Scopes(), mcpCaps.AllowWrite())
	}

	peerCaps, err := cfg.PeerPolicy.EffectiveCapabilities()
	if err != nil {
		t.Fatalf("PeerPolicy.EffectiveCapabilities() error = %v", err)
	}
	if !peerCaps.Has(policy.ScopeRead) || peerCaps.Has(policy.ScopeTranscriptRead) || peerCaps.AllowWrite() {
		t.Fatalf("read-only PeerPolicy unexpectedly granted transcript or write: %v", peerCaps.Scopes())
	}

	roMCP := MCPConfig{ReadOnly: true, Scopes: []string{policy.ScopeTranscriptRead}}
	if caps, err := roMCP.EffectiveCapabilities(); err != nil || caps.Has(policy.ScopeTranscriptRead) || caps != policy.ReadOnly() {
		t.Fatalf("read_only MCPConfig = (%v, %v), want ReadOnly without transcript:read", caps.Scopes(), err)
	}
	roPeer := PeerPolicyConfig{ReadOnly: true, Scopes: []string{policy.ScopeTranscriptRead}}
	if caps, err := roPeer.EffectiveCapabilities(); err != nil || caps.Has(policy.ScopeTranscriptRead) || caps != policy.ReadOnly() {
		t.Fatalf("read_only PeerPolicyConfig = (%v, %v), want ReadOnly without transcript:read", caps.Scopes(), err)
	}

	if !slices.Equal(cfg.Server.Scopes, []string{policy.ScopeRead, policy.ScopeTranscriptRead}) {
		t.Fatalf("Server.Scopes = %v", cfg.Server.Scopes)
	}
	if !slices.Equal(cfg.Server.Users[0].Scopes, []string{policy.ScopeTranscriptRead}) {
		t.Fatalf("Server.Users[0].Scopes = %v", cfg.Server.Users[0].Scopes)
	}
	if !slices.Equal(cfg.Server.SSO.UserScopes["reader@example.com"], []string{policy.ScopeRead, policy.ScopeTranscriptRead}) {
		t.Fatalf("Server.SSO.UserScopes = %v", cfg.Server.SSO.UserScopes)
	}
	if err := cfg.Server.Validate(); err != nil {
		t.Fatalf("Server.Validate() error = %v", err)
	}

	badPath := filepath.Join(t.TempDir(), "bad.toml")
	if err := os.WriteFile(badPath, []byte("auto_stores=false\n[mcp]\nscopes=['transcript:write']\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AX_CONFIG", badPath)
	if _, err := Load(); err == nil || !strings.Contains(err.Error(), policy.ScopeTranscriptRead) {
		t.Fatalf("expected error listing %q, got %v", policy.ScopeTranscriptRead, err)
	}
}
