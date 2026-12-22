package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestDefaultLocationConfig(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	t.Setenv("AX_CONFIG", path)
	if cfg, err := Load(); err != nil || cfg.DefaultLocation != "live" {
		t.Fatalf("without config: location %q, err %v", cfg.DefaultLocation, err)
	}
	for _, location := range []string{"all", "live", "invalid"} {
		if err := os.WriteFile(path, []byte("default_location = \""+location+"\"\nauto_stores = false\n"), 0600); err != nil {
			t.Fatal(err)
		}
		cfg, err := Load()
		if (err != nil) != (location == "invalid") || cfg.DefaultLocation != location {
			t.Fatalf("default_location %q: got %q, err %v", location, cfg.DefaultLocation, err)
		}
	}
}

func TestYankSeparatorConfig(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	t.Setenv("AX_CONFIG", path)
	if cfg, err := Load(); err != nil || cfg.YankSeparator != "newline" {
		t.Fatalf("default separator: %q, %v", cfg.YankSeparator, err)
	}
	for _, value := range []string{"newline", "comma", "", "space"} {
		if err := os.WriteFile(path, []byte("auto_stores = false\nyank_separator = \""+value+"\"\n"), 0600); err != nil {
			t.Fatal(err)
		}
		cfg, err := Load()
		valid := value == "newline" || value == "comma"
		if (err == nil) != valid || valid && cfg.YankSeparator != value {
			t.Fatalf("yank_separator %q: got %q, err %v", value, cfg.YankSeparator, err)
		}
	}
}

func TestPickerLayoutConfig(t *testing.T) {
	for _, layout := range []string{"stacked", "side-by-side", "invalid"} {
		path := filepath.Join(t.TempDir(), "config.toml")
		if err := os.WriteFile(path, []byte("layout = \""+layout+"\"\nmouse = false\noffline = true\nauto_stores = false\n"), 0600); err != nil {
			t.Fatal(err)
		}
		t.Setenv("AX_CONFIG", path)
		cfg, err := Load()
		if layout == "invalid" {
			if err == nil {
				t.Fatal("invalid layout accepted")
			}
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		if cfg.Layout != layout || cfg.Mouse == nil || *cfg.Mouse {
			t.Fatalf("layout/mouse not loaded: %+v", cfg)
		}
	}
}
