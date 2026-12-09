package config

import (
	"os"
	"path/filepath"
	"testing"
)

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
