package webtheme

import (
	"os"
	"path/filepath"
	"testing"
)

func TestValidateColor(t *testing.T) {
	valid := []struct {
		in   string
		want string
	}{
		{"#FFF", "#fff"},
		{"#1a1b26", "#1a1b26"},
		{"#7aa2f7cc", "#7aa2f7cc"},
		{"rgb(26, 27, 38)", "rgb(26, 27, 38)"},
		{"rgba(192, 202, 245, 0.16)", "rgba(192, 202, 245, 0.16)"},
	}
	for _, tc := range valid {
		got, ok := ValidateColor(tc.in)
		if !ok || got != tc.want {
			t.Errorf("ValidateColor(%q) = (%q, %v), want (%q, true)", tc.in, got, ok, tc.want)
		}
	}

	invalid := []string{
		"",
		"#12",
		"#gggggg",
		"red",
		"rgb(256, 0, 0)",
		"rgba(10, 20, 30, 1.5)",
		"#111318; body { display: none }",
		"url(https://evil.example)",
	}
	for _, in := range invalid {
		if got, ok := ValidateColor(in); ok {
			t.Errorf("ValidateColor(%q) unexpectedly accepted as %q", in, got)
		}
	}
}

func TestBuiltInAndExternalThemeProfiles(t *testing.T) {
	dir := t.TempDir()
	themesDir := filepath.Join(dir, ThemesDirName)
	if err := os.MkdirAll(themesDir, 0o700); err != nil {
		t.Fatal(err)
	}

	customTOML := `
name = "Nord Frost"
appearance = "dark"

[colors]
bg = "#2e3440"
surface_1 = "#242933"
accent = "#88c0d0"
invalid_token = "#ffffff"
fg = "not-a-color"
`
	if err := os.WriteFile(filepath.Join(themesDir, "nord-frost.toml"), []byte(customTOML), 0o600); err != nil {
		t.Fatal(err)
	}

	overrideLight := `
name = "Paper Light"
appearance = "light"

[colors]
bg = "#faf9f5"
`
	if err := os.WriteFile(filepath.Join(themesDir, "light.toml"), []byte(overrideLight), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(filepath.Join(themesDir, "broken.toml"), []byte("not valid = [toml"), 0o600); err != nil {
		t.Fatal(err)
	}

	profiles, gotDir := LoadProfiles(dir)
	if gotDir != themesDir {
		t.Fatalf("dir = %q, want %q", gotDir, themesDir)
	}
	wantOrder := []string{"dark", "light", "tokyo-night", "dracula", "alucard", "og-steam", "win95", "gruvbox-dark", "gruvbox-light", "nord-frost"}
	if len(profiles) != len(wantOrder) {
		t.Fatalf("profiles len = %d, want %d: %+v", len(profiles), len(wantOrder), profiles)
	}
	for i, wantID := range wantOrder {
		if profiles[i].ID != wantID {
			t.Fatalf("profiles[%d].ID = %q, want %q", i, profiles[i].ID, wantID)
		}
		for _, tok := range Tokens() {
			if _, ok := ValidateColor(profiles[i].Colors[tok.Key]); !ok {
				t.Fatalf("profile %q has invalid color for %q: %q", profiles[i].ID, tok.Key, profiles[i].Colors[tok.Key])
			}
		}
	}

	light := Resolve(profiles, "light")
	if light.BuiltIn || light.Name != "Paper Light" || light.Colors["bg"] != "#faf9f5" || light.Colors["fg"] != lightBase["fg"] {
		t.Fatalf("unexpected overridden light profile: %+v", light)
	}

	tokyo := Resolve(profiles, "tokyo-night")
	if !tokyo.BuiltIn || tokyo.Appearance != "dark" || tokyo.Colors["bg"] != "#1a1b26" || tokyo.Colors["accent"] != "#7aa2f7" {
		t.Fatalf("unexpected tokyo-night profile: %+v", tokyo)
	}

	dracula := Resolve(profiles, "dracula")
	if !dracula.BuiltIn || dracula.Appearance != "dark" || dracula.Colors["bg"] != "#282a36" || dracula.Colors["accent"] != "#bd93f9" {
		t.Fatalf("unexpected dracula profile: %+v", dracula)
	}

	alucard := Resolve(profiles, "alucard")
	if !alucard.BuiltIn || alucard.Appearance != "light" || alucard.Colors["bg"] != "#fffbeb" || alucard.Colors["accent"] != "#644ac9" {
		t.Fatalf("unexpected alucard profile: %+v", alucard)
	}

	ogSteam := Resolve(profiles, "og-steam")
	if !ogSteam.BuiltIn || ogSteam.Appearance != "dark" || ogSteam.Colors["bg"] != "#3e4637" || ogSteam.Colors["accent"] != "#c4b550" {
		t.Fatalf("unexpected og-steam profile: %+v", ogSteam)
	}

	win95 := Resolve(profiles, "win95")
	if !win95.BuiltIn || win95.Appearance != "light" || win95.Colors["surface_1"] != "#c0c0c0" || win95.Colors["accent"] != "#000080" {
		t.Fatalf("unexpected win95 profile: %+v", win95)
	}

	gruvDark := Resolve(profiles, "gruvbox-dark")
	if !gruvDark.BuiltIn || gruvDark.Appearance != "dark" || gruvDark.Colors["bg"] != "#282828" || gruvDark.Colors["accent"] != "#fabd2f" {
		t.Fatalf("unexpected gruvbox-dark profile: %+v", gruvDark)
	}

	gruvLight := Resolve(profiles, "gruvbox-light")
	if !gruvLight.BuiltIn || gruvLight.Appearance != "light" || gruvLight.Colors["bg"] != "#fbf1c7" || gruvLight.Colors["accent"] != "#a43502" {
		t.Fatalf("unexpected gruvbox-light profile: %+v", gruvLight)
	}

	nord := Resolve(profiles, "nord-frost")
	if nord.BuiltIn || nord.Name != "Nord Frost" || nord.Colors["bg"] != "#2e3440" || nord.Colors["accent"] != "#88c0d0" || nord.Colors["fg"] != darkBase["fg"] {
		t.Fatalf("unexpected custom nord profile: %+v", nord)
	}
	if _, leaked := nord.Colors["invalid_token"]; leaked {
		t.Fatal("unknown token leaked into profile colors")
	}

	fallback := Resolve(profiles, "does-not-exist", "tokyo-night")
	if fallback.ID != "tokyo-night" {
		t.Fatalf("fallback = %q, want tokyo-night", fallback.ID)
	}
}
