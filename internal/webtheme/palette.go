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
		{ID: "dark", Name: "AX Dark", Appearance: "dark", BuiltIn: true, Colors: maps.Clone(darkBase)},
		{ID: "light", Name: "AX Light", Appearance: "light", BuiltIn: true, Colors: maps.Clone(lightBase)},
		{ID: "tokyo-night", Name: "Tokyo Night", Appearance: "dark", BuiltIn: true, Colors: maps.Clone(tokyoNightColors)},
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
