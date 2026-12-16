package webtheme

import (
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"github.com/BurntSushi/toml"
	"github.com/agentswitch-org/ax/internal/axdir"
)

const FileName = "web-palette.toml"

type Palette struct {
	Dark  map[string]string `json:"dark,omitempty" toml:"dark"`
	Light map[string]string `json:"light,omitempty" toml:"light"`
}

type TokenSpec struct {
	Key    string `json:"key"`
	CSSVar string `json:"css_var"`
	Group  string `json:"group"`
	Label  string `json:"label"`
	Dark   string `json:"dark"`
	Light  string `json:"light"`
}

var defaultTokens = []TokenSpec{
	{Key: "bg", CSSVar: "--bg", Group: "Surfaces", Label: "Workspace", Dark: "#111318", Light: "#ffffff"},
	{Key: "surface_1", CSSVar: "--surface-1", Group: "Surfaces", Label: "Chrome rail", Dark: "#161920", Light: "#f3f5f8"},
	{Key: "surface_2", CSSVar: "--surface-2", Group: "Surfaces", Label: "Control fill", Dark: "#1d212b", Light: "#e8ecf2"},
	{Key: "surface_3", CSSVar: "--surface-3", Group: "Surfaces", Label: "Control hover", Dark: "#262b38", Light: "#dde2ec"},
	{Key: "modal_bg", CSSVar: "--modal-bg", Group: "Surfaces", Label: "Modal", Dark: "#181c24", Light: "#ffffff"},
	{Key: "code_bg", CSSVar: "--code-bg", Group: "Surfaces", Label: "Code block", Dark: "#0d1016", Light: "#f5f7fa"},
	{Key: "pty_bg", CSSVar: "--pty-bg", Group: "Surfaces", Label: "Terminal", Dark: "#0a0c10", Light: "#0c0e14"},

	{Key: "bright", CSSVar: "--bright", Group: "Text", Label: "Headings", Dark: "#f4f6fa", Light: "#0f131a"},
	{Key: "fg", CSSVar: "--fg", Group: "Text", Label: "Primary text", Dark: "#dce1ea", Light: "#1d232e"},
	{Key: "dim", CSSVar: "--dim", Group: "Text", Label: "Secondary text", Dark: "#949eae", Light: "#525d70"},
	{Key: "dimmer", CSSVar: "--dimmer", Group: "Text", Label: "Muted hints", Dark: "#7d8799", Light: "#5e697c"},

	{Key: "accent", CSSVar: "--accent", Group: "Accent & Brand", Label: "Primary button", Dark: "#b2e986", Light: "#b2e986"},
	{Key: "accent_ink", CSSVar: "--accent-ink", Group: "Accent & Brand", Label: "Button text", Dark: "#132100", Light: "#132100"},
	{Key: "brand_fg", CSSVar: "--brand-fg", Group: "Accent & Brand", Label: "AX wordmark", Dark: "#b2e986", Light: "#0f131a"},
	{Key: "border_focus", CSSVar: "--border-focus", Group: "Accent & Brand", Label: "Focus rail", Dark: "#b2e986", Light: "#5ba83a"},
	{Key: "cyan", CSSVar: "--cyan", Group: "Accent & Brand", Label: "Accent ink", Dark: "#b2e986", Light: "#2d6b1e"},

	{Key: "border", CSSVar: "--border", Group: "Borders", Label: "Hairline", Dark: "rgba(203, 213, 225, 0.08)", Light: "rgba(15, 23, 42, 0.08)"},
	{Key: "border_strong", CSSVar: "--border-strong", Group: "Borders", Label: "Divider", Dark: "rgba(203, 213, 225, 0.15)", Light: "rgba(15, 23, 42, 0.15)"},
	{Key: "pane_seam", CSSVar: "--pane-seam", Group: "Borders", Label: "Pane seam", Dark: "rgba(203, 213, 225, 0.22)", Light: "rgba(15, 23, 42, 0.22)"},

	{Key: "green", CSSVar: "--green", Group: "Status", Label: "Live / working", Dark: "#52d282", Light: "#167a3e"},
	{Key: "yellow", CSSVar: "--yellow", Group: "Status", Label: "Warning / YOLO", Dark: "#f2c464", Light: "#945800"},
	{Key: "red", CSSVar: "--red", Group: "Status", Label: "Attention / error", Dark: "#f47272", Light: "#b92b27"},
	{Key: "magenta", CSSVar: "--magenta", Group: "Status", Label: "Marked rows", Dark: "#cfa3ff", Light: "#6e249c"},

	{Key: "h_claude", CSSVar: "--h-claude", Group: "Harnesses", Label: "Claude", Dark: "#f0a868", Light: "#a84e00"},
	{Key: "h_pi", CSSVar: "--h-pi", Group: "Harnesses", Label: "Pi", Dark: "#c69ef5", Light: "#672399"},
	{Key: "h_codex", CSSVar: "--h-codex", Group: "Harnesses", Label: "Codex", Dark: "#72d488", Light: "#167a3e"},
	{Key: "h_opencode", CSSVar: "--h-opencode", Group: "Harnesses", Label: "OpenCode", Dark: "#7cb9f2", Light: "#13539d"},
	{Key: "h_grok", CSSVar: "--h-grok", Group: "Harnesses", Label: "Grok", Dark: "#f08989", Light: "#b02441"},
	{Key: "h_agy", CSSVar: "--h-agy", Group: "Harnesses", Label: "Agy", Dark: "#62d8cf", Light: "#0b6b6b"},
}

var tokenIndex = func() map[string]TokenSpec {
	m := make(map[string]TokenSpec, len(defaultTokens))
	for _, t := range defaultTokens {
		m[t.Key] = t
	}
	return m
}()

var (
	hexColorRe  = regexp.MustCompile(`^#(?:[0-9a-fA-F]{3}|[0-9a-fA-F]{4}|[0-9a-fA-F]{6}|[0-9a-fA-F]{8})$`)
	rgbaColorRe = regexp.MustCompile(`^rgba?\(\s*(\d{1,3})\s*,\s*(\d{1,3})\s*,\s*(\d{1,3})(?:\s*,\s*(0|1|0?\.\d+|1\.0+))?\s*\)$`)
)

func Tokens() []TokenSpec {
	out := make([]TokenSpec, len(defaultTokens))
	copy(out, defaultTokens)
	return out
}

func Defaults() Palette {
	dark := make(map[string]string, len(defaultTokens))
	light := make(map[string]string, len(defaultTokens))
	for _, t := range defaultTokens {
		dark[t.Key] = t.Dark
		light[t.Key] = t.Light
	}
	return Palette{Dark: dark, Light: light}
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

func sanitizeModeAgainst(mode string, raw, base map[string]string) (map[string]string, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	out := make(map[string]string, len(raw))
	for k, v := range raw {
		key := strings.ToLower(strings.TrimSpace(k))
		spec, ok := tokenIndex[key]
		if !ok {
			return nil, fmt.Errorf("palette.%s: unknown color token %q", mode, k)
		}
		trimmed := strings.TrimSpace(v)
		if trimmed == "" {
			continue
		}
		clean, valid := ValidateColor(trimmed)
		if !valid {
			return nil, fmt.Errorf("palette.%s.%s: invalid color %q", mode, key, v)
		}
		def := spec.Dark
		if mode == "light" {
			def = spec.Light
		}
		if baseVal, ok := base[key]; ok && baseVal != "" {
			def = baseVal
		}
		if clean == strings.ToLower(def) {
			continue
		}
		out[key] = clean
	}
	if len(out) == 0 {
		return nil, nil
	}
	return out, nil
}

func Sanitize(p Palette) (Palette, error) {
	return SanitizeAgainst(p, Palette{})
}

func SanitizeAgainst(p, base Palette) (Palette, error) {
	dark, err := sanitizeModeAgainst("dark", p.Dark, base.Dark)
	if err != nil {
		return Palette{}, err
	}
	light, err := sanitizeModeAgainst("light", p.Light, base.Light)
	if err != nil {
		return Palette{}, err
	}
	return Palette{Dark: dark, Light: light}, nil
}

func Merge(layers ...Palette) Palette {
	eff := Defaults()
	for _, layer := range layers {
		for k, v := range layer.Dark {
			if _, ok := tokenIndex[k]; ok {
				if clean, valid := ValidateColor(v); valid {
					eff.Dark[k] = clean
				}
			}
		}
		for k, v := range layer.Light {
			if _, ok := tokenIndex[k]; ok {
				if clean, valid := ValidateColor(v); valid {
					eff.Light[k] = clean
				}
			}
		}
	}
	return eff
}

func FilePath(configDir string) string {
	return filepath.Join(filepath.Clean(configDir), FileName)
}

func LoadFile(configDir string) (Palette, error) {
	dir := filepath.Clean(configDir)
	root, err := os.OpenRoot(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return Palette{}, nil
		}
		return Palette{}, err
	}
	defer root.Close()
	data, err := root.ReadFile(FileName)
	if err != nil {
		if os.IsNotExist(err) {
			return Palette{}, nil
		}
		return Palette{}, err
	}
	var raw Palette
	if _, err := toml.Decode(string(data), &raw); err != nil {
		return Palette{}, fmt.Errorf("decode %s: %w", FileName, err)
	}
	return Sanitize(raw)
}

func Load(configDir string, base Palette) (effective Palette, custom Palette, path string, err error) {
	path = FilePath(configDir)
	cleanBase, err := Sanitize(base)
	if err != nil {
		return Defaults(), Palette{}, path, err
	}
	filePal, fileErr := LoadFile(configDir)
	if fileErr != nil {
		return Merge(cleanBase), cleanBase, path, fileErr
	}
	custom = Palette{}
	if len(cleanBase.Dark) > 0 || len(filePal.Dark) > 0 {
		custom.Dark = map[string]string{}
		maps.Copy(custom.Dark, cleanBase.Dark)
		maps.Copy(custom.Dark, filePal.Dark)
	}
	if len(cleanBase.Light) > 0 || len(filePal.Light) > 0 {
		custom.Light = map[string]string{}
		maps.Copy(custom.Light, cleanBase.Light)
		maps.Copy(custom.Light, filePal.Light)
	}
	return Merge(cleanBase, filePal), custom, path, nil
}

func FormatTOML(p Palette) string {
	var b strings.Builder
	writeSection := func(name string, vals map[string]string) {
		if len(vals) == 0 {
			return
		}
		if b.Len() > 0 {
			b.WriteByte('\n')
		}
		fmt.Fprintf(&b, "[%s]\n", name)
		for _, spec := range defaultTokens {
			if v, ok := vals[spec.Key]; ok && v != "" {
				fmt.Fprintf(&b, "%s = %q\n", spec.Key, v)
			}
		}
	}
	writeSection("dark", p.Dark)
	writeSection("light", p.Light)
	return b.String()
}

func SaveFile(configDir string, p Palette) (Palette, error) {
	return SaveFileWithBase(configDir, Palette{}, p)
}

func SaveFileWithBase(configDir string, base, p Palette) (Palette, error) {
	cleanBase, _ := Sanitize(base)
	clean, err := SanitizeAgainst(p, cleanBase)
	if err != nil {
		return Palette{}, err
	}
	dir := filepath.Clean(configDir)
	if dir == "" || dir == "." {
		return Palette{}, errors.New("invalid config directory")
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return Palette{}, err
	}
	lockPath := filepath.Join(dir, ".web-palette.lock")
	err = axdir.WithLock(lockPath, func() error {
		return axdir.WriteFileAtomic(filepath.Join(dir, FileName), []byte(FormatTOML(clean)), 0o600)
	})
	if err != nil {
		return Palette{}, err
	}
	return clean, nil
}

func Equal(a, b Palette) bool {
	return maps.Equal(a.Dark, b.Dark) && maps.Equal(a.Light, b.Light)
}
