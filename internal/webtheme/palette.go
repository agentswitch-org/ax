package webtheme

import (
	"cmp"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/BurntSushi/toml"
)

const ThemesDirName = "themes"

type TokenSpec struct {
	Key    string `json:"key"`
	CSSVar string `json:"css_var"`
}

type Profile struct {
	ID         string            `json:"id"`
	Name       string            `json:"name"`
	Appearance string            `json:"appearance"`
	BuiltIn    bool              `json:"built_in"`
	Colors     map[string]string `json:"colors"`
}

type fileProfile struct {
	Name       string            `toml:"name"`
	Appearance string            `toml:"appearance"`
	Colors     map[string]string `toml:"colors"`
}

var tokenSpecs = []TokenSpec{
	{Key: "bg", CSSVar: "--bg"},
	{Key: "surface_1", CSSVar: "--surface-1"},
	{Key: "surface_2", CSSVar: "--surface-2"},
	{Key: "surface_3", CSSVar: "--surface-3"},
	{Key: "modal_bg", CSSVar: "--modal-bg"},
	{Key: "code_bg", CSSVar: "--code-bg"},
	{Key: "pty_bg", CSSVar: "--pty-bg"},
	{Key: "bright", CSSVar: "--bright"},
	{Key: "fg", CSSVar: "--fg"},
	{Key: "dim", CSSVar: "--dim"},
	{Key: "dimmer", CSSVar: "--dimmer"},
	{Key: "accent", CSSVar: "--accent"},
	{Key: "accent_ink", CSSVar: "--accent-ink"},
	{Key: "brand_fg", CSSVar: "--brand-fg"},
	{Key: "border_focus", CSSVar: "--border-focus"},
	{Key: "cyan", CSSVar: "--cyan"},
	{Key: "border", CSSVar: "--border"},
	{Key: "border_strong", CSSVar: "--border-strong"},
	{Key: "pane_seam", CSSVar: "--pane-seam"},
	{Key: "green", CSSVar: "--green"},
	{Key: "yellow", CSSVar: "--yellow"},
	{Key: "red", CSSVar: "--red"},
	{Key: "magenta", CSSVar: "--magenta"},
	{Key: "h_claude", CSSVar: "--h-claude"},
	{Key: "h_pi", CSSVar: "--h-pi"},
	{Key: "h_codex", CSSVar: "--h-codex"},
	{Key: "h_opencode", CSSVar: "--h-opencode"},
	{Key: "h_grok", CSSVar: "--h-grok"},
	{Key: "h_agy", CSSVar: "--h-agy"},
}

var allowedTokens = func() map[string]bool {
	m := make(map[string]bool, len(tokenSpecs))
	for _, t := range tokenSpecs {
		m[t.Key] = true
	}
	return m
}()

var darkBase = map[string]string{
	"bg":            "#111318",
	"surface_1":     "#161920",
	"surface_2":     "#1d212b",
	"surface_3":     "#262b38",
	"modal_bg":      "#181c24",
	"code_bg":       "#0d1016",
	"pty_bg":        "#0a0c10",
	"bright":        "#f4f6fa",
	"fg":            "#dce1ea",
	"dim":           "#949eae",
	"dimmer":        "#7d8799",
	"accent":        "#b2e986",
	"accent_ink":    "#132100",
	"brand_fg":      "#b2e986",
	"border_focus":  "#b2e986",
	"cyan":          "#b2e986",
	"border":        "rgba(203, 213, 225, 0.08)",
	"border_strong": "rgba(203, 213, 225, 0.15)",
	"pane_seam":     "rgba(203, 213, 225, 0.22)",
	"green":         "#52d282",
	"yellow":        "#f2c464",
	"red":           "#f47272",
	"magenta":       "#cfa3ff",
	"h_claude":      "#f0a868",
	"h_pi":          "#c69ef5",
	"h_codex":       "#72d488",
	"h_opencode":    "#7cb9f2",
	"h_grok":        "#f08989",
	"h_agy":         "#62d8cf",
}

var lightBase = map[string]string{
	"bg":            "#ffffff",
	"surface_1":     "#f3f5f8",
	"surface_2":     "#e8ecf2",
	"surface_3":     "#dde2ec",
	"modal_bg":      "#ffffff",
	"code_bg":       "#f5f7fa",
	"pty_bg":        "#0c0e14",
	"bright":        "#0f131a",
	"fg":            "#1d232e",
	"dim":           "#525d70",
	"dimmer":        "#5e697c",
	"accent":        "#b2e986",
	"accent_ink":    "#132100",
	"brand_fg":      "#0f131a",
	"border_focus":  "#5ba83a",
	"cyan":          "#2d6b1e",
	"border":        "rgba(15, 23, 42, 0.08)",
	"border_strong": "rgba(15, 23, 42, 0.15)",
	"pane_seam":     "rgba(15, 23, 42, 0.22)",
	"green":         "#167a3e",
	"yellow":        "#945800",
	"red":           "#b92b27",
	"magenta":       "#6e249c",
	"h_claude":      "#a84e00",
	"h_pi":          "#672399",
	"h_codex":       "#167a3e",
	"h_opencode":    "#13539d",
	"h_grok":        "#b02441",
	"h_agy":         "#0b6b6b",
}

var tokyoNightColors = map[string]string{
	"bg":            "#1a1b26",
	"surface_1":     "#16161e",
	"surface_2":     "#24283b",
	"surface_3":     "#2f3549",
	"modal_bg":      "#1f2335",
	"code_bg":       "#16161e",
	"pty_bg":        "#13141c",
	"bright":        "#e2e8ff",
	"fg":            "#c0caf5",
	"dim":           "#9aa5ce",
	"dimmer":        "#7c86ad",
	"accent":        "#7aa2f7",
	"accent_ink":    "#11131d",
	"brand_fg":      "#7aa2f7",
	"border_focus":  "#7aa2f7",
	"cyan":          "#7dcfff",
	"border":        "rgba(192, 202, 245, 0.08)",
	"border_strong": "rgba(192, 202, 245, 0.16)",
	"pane_seam":     "rgba(192, 202, 245, 0.24)",
	"green":         "#9ece6a",
	"yellow":        "#e0af68",
	"red":           "#f7768e",
	"magenta":       "#bb9af7",
	"h_claude":      "#ff9e64",
	"h_pi":          "#bb9af7",
	"h_codex":       "#9ece6a",
	"h_opencode":    "#7aa2f7",
	"h_grok":        "#f7768e",
	"h_agy":         "#73daca",
}

var draculaColors = map[string]string{
	"bg":            "#282a36",
	"surface_1":     "#21222c",
	"surface_2":     "#343746",
	"surface_3":     "#44475a",
	"modal_bg":      "#282a36",
	"code_bg":       "#21222c",
	"pty_bg":        "#1e1f29",
	"bright":        "#ffffff",
	"fg":            "#f8f8f2",
	"dim":           "#b4bfdf",
	"dimmer":        "#94a2ce",
	"accent":        "#bd93f9",
	"accent_ink":    "#1e1f29",
	"brand_fg":      "#bd93f9",
	"border_focus":  "#bd93f9",
	"cyan":          "#8be9fd",
	"border":        "rgba(248, 248, 242, 0.08)",
	"border_strong": "rgba(248, 248, 242, 0.16)",
	"pane_seam":     "rgba(248, 248, 242, 0.24)",
	"green":         "#50fa7b",
	"yellow":        "#f1fa8c",
	"red":           "#ff6e6e",
	"magenta":       "#ff79c6",
	"h_claude":      "#ffb86c",
	"h_pi":          "#bd93f9",
	"h_codex":       "#50fa7b",
	"h_opencode":    "#8be9fd",
	"h_grok":        "#ff79c6",
	"h_agy":         "#f1fa8c",
}

var alucardColors = map[string]string{
	"bg":            "#fffbeb",
	"surface_1":     "#f3ecd4",
	"surface_2":     "#e8dfc0",
	"surface_3":     "#dcd0aa",
	"modal_bg":      "#fffbeb",
	"code_bg":       "#f7f2df",
	"pty_bg":        "#282a36",
	"bright":        "#1f1f1f",
	"fg":            "#1f1f1f",
	"dim":           "#524d38",
	"dimmer":        "#5f5a42",
	"accent":        "#644ac9",
	"accent_ink":    "#fffbeb",
	"brand_fg":      "#5b41bf",
	"border_focus":  "#644ac9",
	"cyan":          "#036a96",
	"border":        "rgba(31, 31, 31, 0.10)",
	"border_strong": "rgba(31, 31, 31, 0.20)",
	"pane_seam":     "rgba(31, 31, 31, 0.28)",
	"green":         "#14710a",
	"yellow":        "#766110",
	"red":           "#b62f20",
	"magenta":       "#a3144d",
	"h_claude":      "#9a450e",
	"h_pi":          "#5b41bf",
	"h_codex":       "#14710a",
	"h_opencode":    "#036a96",
	"h_grok":        "#a3144d",
	"h_agy":         "#766110",
}

var ogSteamColors = map[string]string{
	"bg":            "#3e4637",
	"surface_1":     "#4c5844",
	"surface_2":     "#56644d",
	"surface_3":     "#637359",
	"modal_bg":      "#4c5844",
	"code_bg":       "#2e3529",
	"pty_bg":        "#21261d",
	"bright":        "#ffffff",
	"fg":            "#e2e7dd",
	"dim":           "#cdd6c4",
	"dimmer":        "#c4ceba",
	"accent":        "#c4b550",
	"accent_ink":    "#1f241b",
	"brand_fg":      "#e5d774",
	"border_focus":  "#c4b550",
	"cyan":          "#e5d774",
	"border":        "rgba(216, 222, 211, 0.16)",
	"border_strong": "rgba(216, 222, 211, 0.30)",
	"pane_seam":     "#282e22",
	"green":         "#b8e67e",
	"yellow":        "#f2df74",
	"red":           "#ffc0c0",
	"magenta":       "#e2c4ff",
	"h_claude":      "#f5c284",
	"h_pi":          "#dfbefa",
	"h_codex":       "#b8e67e",
	"h_opencode":    "#aad4f8",
	"h_grok":        "#ffc0c0",
	"h_agy":         "#9ce6d8",
}

var win95Colors = map[string]string{
	"bg":            "#ffffff",
	"surface_1":     "#c0c0c0",
	"surface_2":     "#d4d4d4",
	"surface_3":     "#b0b0b0",
	"modal_bg":      "#c0c0c0",
	"code_bg":       "#f0f0f0",
	"pty_bg":        "#000000",
	"bright":        "#000000",
	"fg":            "#000000",
	"dim":           "#333333",
	"dimmer":        "#454545",
	"accent":        "#000080",
	"accent_ink":    "#ffffff",
	"brand_fg":      "#000080",
	"border_focus":  "#000080",
	"cyan":          "#005454",
	"border":        "rgba(0, 0, 0, 0.22)",
	"border_strong": "#808080",
	"pane_seam":     "#404040",
	"green":         "#005a00",
	"yellow":        "#6e4700",
	"red":           "#9e0000",
	"magenta":       "#6b006b",
	"h_claude":      "#803400",
	"h_pi":          "#660066",
	"h_codex":       "#005a00",
	"h_opencode":    "#000080",
	"h_grok":        "#990024",
	"h_agy":         "#005454",
}

var gruvboxDarkColors = map[string]string{
	"bg":            "#282828",
	"surface_1":     "#1d2021",
	"surface_2":     "#3c3836",
	"surface_3":     "#504945",
	"modal_bg":      "#282828",
	"code_bg":       "#1d2021",
	"pty_bg":        "#1d2021",
	"bright":        "#fbf1c7",
	"fg":            "#ebdbb2",
	"dim":           "#bdae93",
	"dimmer":        "#a89984",
	"accent":        "#fabd2f",
	"accent_ink":    "#1d2021",
	"brand_fg":      "#fabd2f",
	"border_focus":  "#fabd2f",
	"cyan":          "#8ec07c",
	"border":        "rgba(235, 219, 178, 0.09)",
	"border_strong": "rgba(235, 219, 178, 0.18)",
	"pane_seam":     "rgba(235, 219, 178, 0.26)",
	"green":         "#b8bb26",
	"yellow":        "#fabd2f",
	"red":           "#fc5b47",
	"magenta":       "#d3869b",
	"h_claude":      "#fe8019",
	"h_pi":          "#d3869b",
	"h_codex":       "#b8bb26",
	"h_opencode":    "#83a598",
	"h_grok":        "#fc5b47",
	"h_agy":         "#8ec07c",
}

var gruvboxLightColors = map[string]string{
	"bg":            "#fbf1c7",
	"surface_1":     "#ebdbb2",
	"surface_2":     "#dfd0a8",
	"surface_3":     "#d5c4a1",
	"modal_bg":      "#fbf1c7",
	"code_bg":       "#f2e5bc",
	"pty_bg":        "#282828",
	"bright":        "#282828",
	"fg":            "#3c3836",
	"dim":           "#504945",
	"dimmer":        "#5e554e",
	"accent":        "#a43502",
	"accent_ink":    "#fbf1c7",
	"brand_fg":      "#a43502",
	"border_focus":  "#a43502",
	"cyan":          "#35684a",
	"border":        "rgba(40, 40, 40, 0.11)",
	"border_strong": "rgba(40, 40, 40, 0.22)",
	"pane_seam":     "rgba(40, 40, 40, 0.30)",
	"green":         "#5d5a08",
	"yellow":        "#7d510a",
	"red":           "#9d0006",
	"magenta":       "#803463",
	"h_claude":      "#a43502",
	"h_pi":          "#803463",
	"h_codex":       "#5d5a08",
	"h_opencode":    "#076678",
	"h_grok":        "#9d0006",
	"h_agy":         "#35684a",
}

var (
	hexColorRe  = regexp.MustCompile(`^#(?:[0-9a-fA-F]{3}|[0-9a-fA-F]{4}|[0-9a-fA-F]{6}|[0-9a-fA-F]{8})$`)
	rgbaColorRe = regexp.MustCompile(`^rgba?\(\s*(\d{1,3})\s*,\s*(\d{1,3})\s*,\s*(\d{1,3})(?:\s*,\s*(0|1|0?\.\d+|1\.0+))?\s*\)$`)
	profileIDRe = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,63}$`)
)

func Tokens() []TokenSpec {
	out := make([]TokenSpec, len(tokenSpecs))
	copy(out, tokenSpecs)
	return out
}

func BuiltInProfiles() []Profile {
	return []Profile{
		{ID: "dark", Name: "AgentSwitch Dark", Appearance: "dark", BuiltIn: true, Colors: maps.Clone(darkBase)},
		{ID: "light", Name: "AgentSwitch Light", Appearance: "light", BuiltIn: true, Colors: maps.Clone(lightBase)},
		{ID: "tokyo-night", Name: "Tokyo Night", Appearance: "dark", BuiltIn: true, Colors: maps.Clone(tokyoNightColors)},
		{ID: "dracula", Name: "Dracula", Appearance: "dark", BuiltIn: true, Colors: maps.Clone(draculaColors)},
		{ID: "alucard", Name: "Alucard", Appearance: "light", BuiltIn: true, Colors: maps.Clone(alucardColors)},
		{ID: "og-steam", Name: "OG Steam", Appearance: "dark", BuiltIn: true, Colors: maps.Clone(ogSteamColors)},
		{ID: "win95", Name: "Windows 95", Appearance: "light", BuiltIn: true, Colors: maps.Clone(win95Colors)},
		{ID: "gruvbox-dark", Name: "Gruvbox Dark", Appearance: "dark", BuiltIn: true, Colors: maps.Clone(gruvboxDarkColors)},
		{ID: "gruvbox-light", Name: "Gruvbox Light", Appearance: "light", BuiltIn: true, Colors: maps.Clone(gruvboxLightColors)},
	}
}

func ValidProfileID(id string) bool {
	return profileIDRe.MatchString(id)
}

func ValidateColor(raw string) (string, bool) {
	v := strings.TrimSpace(raw)
	if v == "" || len(v) > 64 {
		return "", false
	}
	if hexColorRe.MatchString(v) {
		return strings.ToLower(v), true
	}
	m := rgbaColorRe.FindStringSubmatch(v)
	if m == nil {
		return "", false
	}
	r, err1 := strconv.Atoi(m[1])
	g, err2 := strconv.Atoi(m[2])
	b, err3 := strconv.Atoi(m[3])
	if err1 != nil || err2 != nil || err3 != nil || r > 255 || g > 255 || b > 255 {
		return "", false
	}
	if m[4] == "" {
		if strings.HasPrefix(v, "rgba(") {
			return "", false
		}
		return fmt.Sprintf("rgb(%d, %d, %d)", r, g, b), true
	}
	if !strings.HasPrefix(v, "rgba(") {
		return "", false
	}
	a, err := strconv.ParseFloat(m[4], 64)
	if err != nil || a < 0 || a > 1 {
		return "", false
	}
	return fmt.Sprintf("rgba(%d, %d, %d, %s)", r, g, b, m[4]), true
}

func ThemesDir(configDir string) string {
	return filepath.Join(filepath.Clean(configDir), ThemesDirName)
}

func parseProfileFile(id string, data []byte) (Profile, error) {
	var raw fileProfile
	if _, err := toml.Decode(string(data), &raw); err != nil {
		return Profile{}, err
	}
	appearance := strings.ToLower(strings.TrimSpace(raw.Appearance))
	if appearance == "" {
		appearance = "dark"
	}
	if appearance != "dark" && appearance != "light" {
		return Profile{}, fmt.Errorf("invalid appearance %q", raw.Appearance)
	}
	colors := maps.Clone(darkBase)
	if appearance == "light" {
		colors = maps.Clone(lightBase)
	}
	for k, v := range raw.Colors {
		key := strings.ToLower(strings.TrimSpace(k))
		if !allowedTokens[key] {
			continue
		}
		if clean, ok := ValidateColor(v); ok {
			colors[key] = clean
		}
	}
	name := strings.TrimSpace(raw.Name)
	if name == "" {
		name = titleFromID(id)
	}
	return Profile{
		ID:         id,
		Name:       name,
		Appearance: appearance,
		BuiltIn:    false,
		Colors:     colors,
	}, nil
}

func titleFromID(id string) string {
	parts := strings.FieldsFunc(id, func(r rune) bool { return r == '-' || r == '_' })
	for i, part := range parts {
		if len(part) > 0 {
			parts[i] = strings.ToUpper(part[:1]) + part[1:]
		}
	}
	return cmp.Or(strings.Join(parts, " "), id)
}

func LoadProfiles(configDir string) ([]Profile, string) {
	profiles := BuiltInProfiles()
	index := make(map[string]int, len(profiles))
	for i, p := range profiles {
		index[p.ID] = i
	}
	dir := ThemesDir(configDir)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return profiles, dir
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return profiles, dir
	}
	defer root.Close()

	var names []string
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		if !strings.HasSuffix(strings.ToLower(name), ".toml") {
			continue
		}
		names = append(names, name)
	}
	slices.Sort(names)

	for _, name := range names {
		id := strings.ToLower(strings.TrimSuffix(name, filepath.Ext(name)))
		if !ValidProfileID(id) {
			continue
		}
		data, err := root.ReadFile(name)
		if err != nil {
			continue
		}
		prof, err := parseProfileFile(id, data)
		if err != nil {
			continue
		}
		if idx, exists := index[id]; exists {
			profiles[idx] = prof
		} else {
			index[id] = len(profiles)
			profiles = append(profiles, prof)
		}
	}
	return profiles, dir
}

func Resolve(profiles []Profile, candidates ...string) Profile {
	for _, want := range candidates {
		id := strings.ToLower(strings.TrimSpace(want))
		if id == "" {
			continue
		}
		for _, p := range profiles {
			if p.ID == id {
				return p
			}
		}
	}
	if len(profiles) > 0 {
		return profiles[0]
	}
	return BuiltInProfiles()[0]
}

func HasProfile(profiles []Profile, id string) bool {
	want := strings.ToLower(strings.TrimSpace(id))
	for _, p := range profiles {
		if p.ID == want {
			return true
		}
	}
	return false
}

func ProfilesEqual(a, b []Profile) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].ID != b[i].ID ||
			a[i].Name != b[i].Name ||
			a[i].Appearance != b[i].Appearance ||
			a[i].BuiltIn != b[i].BuiltIn ||
			!maps.Equal(a[i].Colors, b[i].Colors) {
			return false
		}
	}
	return true
}
