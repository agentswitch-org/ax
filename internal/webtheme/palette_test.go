package webtheme

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestValidateColor(t *testing.T) {
	valid := []struct {
		in   string
		want string
	}{
		{"#FFF", "#fff"},
		{"#111318", "#111318"},
		{"#b2e986cc", "#b2e986cc"},
		{"rgb(17, 19, 24)", "rgb(17, 19, 24)"},
		{"rgba(203, 213, 225, 0.15)", "rgba(203, 213, 225, 0.15)"},
		{"rgba(15, 23, 42, 0)", "rgba(15, 23, 42, 0)"},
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
		"#1234567",
		"#gggggg",
		"red",
		"rgb(256, 0, 0)",
		"rgba(10, 20, 30)",
		"rgb(10, 20, 30, 0.5)",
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

func TestSaveLoadAndLayering(t *testing.T) {
	dir := t.TempDir()
	base := Palette{
		Dark: map[string]string{"accent": "#7dd3fc"},
	}

	saved, err := SaveFile(dir, Palette{
		Dark:  map[string]string{"bg": "#0e1014", "accent": "#b2e986"},
		Light: map[string]string{"bg": "#fafafa"},
	})
	if err != nil {
		t.Fatalf("SaveFile: %v", err)
	}
	if _, hasDefault := saved.Dark["accent"]; hasDefault {
		t.Fatalf("default accent should be pruned from saved overrides: %+v", saved)
	}
	if saved.Dark["bg"] != "#0e1014" || saved.Light["bg"] != "#fafafa" {
		t.Fatalf("unexpected saved overrides: %+v", saved)
	}

	raw, err := os.ReadFile(filepath.Join(dir, FileName))
	if err != nil {
		t.Fatalf("read written palette file: %v", err)
	}
	if !strings.Contains(string(raw), "[dark]") || !strings.Contains(string(raw), `bg = "#0e1014"`) {
		t.Fatalf("unexpected TOML content:\n%s", string(raw))
	}

	eff, custom, path, err := Load(dir, base)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if path != filepath.Join(dir, FileName) {
		t.Fatalf("path = %q", path)
	}
	if eff.Dark["accent"] != "#7dd3fc" || eff.Dark["bg"] != "#0e1014" || eff.Light["bg"] != "#fafafa" {
		t.Fatalf("unexpected effective palette: dark=%+v light=%+v", eff.Dark, eff.Light)
	}
	if custom.Dark["bg"] != "#0e1014" || custom.Dark["accent"] != "#7dd3fc" {
		t.Fatalf("unexpected custom palette: %+v", custom)
	}
}

func TestSanitizeRejectsUnknownToken(t *testing.T) {
	if _, err := Sanitize(Palette{Dark: map[string]string{"not_a_token": "#ffffff"}}); err == nil {
		t.Fatal("expected error for unknown token")
	}
}
