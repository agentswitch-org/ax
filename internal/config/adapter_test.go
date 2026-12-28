package config

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestLoadAdaptersValidationAndRegistration(t *testing.T) {
	t.Run("registers enabled harness and mux adapters", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "config.toml")
		data := `
auto_stores = false

[[adapter]]
name = "aider"
kind = "harness"
exec = ["~/bin/ax-adapter-aider", "--stdio"]
timeout_ms = 2500

[[adapter]]
name = "custom-mux"
kind = "mux"
exec = ["~/bin/ax-adapter-custom-mux"]

[[adapter]]
name = "disabled-tool"
kind = "harness"
exec = ["/bin/false"]
enabled = false
`
		if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
		t.Setenv("AX_CONFIG", path)

		cfg, err := Load()
		if err != nil {
			t.Fatalf("Load failed: %v", err)
		}
		if len(cfg.Adapters) != 3 {
			t.Fatalf("len(Adapters) = %d, want 3", len(cfg.Adapters))
		}
		aider, ok := cfg.AdapterByName("harness", "aider")
		if !ok {
			t.Fatal("expected enabled harness adapter aider")
		}
		if strings.HasPrefix(aider.Exec[0], "~/") {
			t.Fatalf("expected ~ expansion in exec[0], got %q", aider.Exec[0])
		}
		if aider.TimeoutMS != 2500 {
			t.Fatalf("timeout_ms = %d, want 2500", aider.TimeoutMS)
		}
		if _, ok := cfg.AdapterByName("mux", "custom-mux"); !ok {
			t.Fatal("expected enabled custom mux adapter")
		}
		if _, ok := cfg.AdapterByName("harness", "disabled-tool"); ok {
			t.Fatal("disabled adapter must not be returned by AdapterByName")
		}
		if got := len(cfg.EnabledAdapters("harness")); got != 1 {
			t.Fatalf("EnabledAdapters(harness) = %d, want 1", got)
		}
		if got := len(cfg.EnabledAdapters("")); got != 2 {
			t.Fatalf("EnabledAdapters(all) = %d, want 2", got)
		}

		idx := slices.IndexFunc(cfg.Harnesses, func(h Harness) bool { return h.Name == "aider" })
		if idx < 0 {
			t.Fatal("enabled harness adapter should register a matching Harness entry")
		}
		if cfg.Harnesses[idx].Format != "adapter:aider" {
			t.Fatalf("registered harness format = %q, want adapter:aider", cfg.Harnesses[idx].Format)
		}
		if slices.ContainsFunc(cfg.Harnesses, func(h Harness) bool { return h.Name == "disabled-tool" }) {
			t.Fatal("disabled harness adapter must not register a Harness entry")
		}
	})

	t.Run("overrides format when matching an existing harness", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "config.toml")
		data := `
auto_stores = false

[[adapter]]
name = "claude"
kind = "harness"
exec = ["/usr/local/bin/custom-claude-adapter"]
`
		if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
		t.Setenv("AX_CONFIG", path)

		cfg, err := Load()
		if err != nil {
			t.Fatalf("Load failed: %v", err)
		}
		idx := slices.IndexFunc(cfg.Harnesses, func(h Harness) bool { return h.Name == "claude" })
		if idx < 0 {
			t.Fatal("claude harness missing")
		}
		if cfg.Harnesses[idx].Format != "adapter:claude" {
			t.Fatalf("claude format = %q, want adapter:claude", cfg.Harnesses[idx].Format)
		}
	})

	invalid := []struct {
		name string
		toml string
		want string
	}{
		{
			name: "missing name",
			toml: "[[adapter]]\nkind = 'harness'\nexec = ['/bin/true']\n",
			want: "non-empty name",
		},
		{
			name: "invalid kind",
			toml: "[[adapter]]\nname = 'foo'\nkind = 'editor'\nexec = ['/bin/true']\n",
			want: `kind must be "harness" or "mux"`,
		},
		{
			name: "missing exec",
			toml: "[[adapter]]\nname = 'foo'\nkind = 'harness'\n",
			want: "non-empty exec",
		},
		{
			name: "external Rex adapter cannot be silently redirected to the built-in",
			toml: "[[adapter]]\nname = 'rex'\nkind = 'mux'\nexec = ['ax-adapter-rex']\n",
			want: "conflicts with built-in Rex",
		},
		{
			name: "duplicate kind and name",
			toml: "[[adapter]]\nname = 'foo'\nkind = 'harness'\nexec = ['/bin/true']\n\n[[adapter]]\nname = 'foo'\nkind = 'harness'\nexec = ['/bin/true']\n",
			want: "duplicate harness adapter",
		},
	}
	for _, tc := range invalid {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.toml")
			if err := os.WriteFile(path, []byte("auto_stores = false\n"+tc.toml), 0o600); err != nil {
				t.Fatal(err)
			}
			t.Setenv("AX_CONFIG", path)
			_, err := Load()
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Load error = %v, want substring %q", err, tc.want)
			}
		})
	}
}
