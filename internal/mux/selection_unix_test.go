//go:build unix

package mux

import (
	"path/filepath"
	"testing"
)

func TestBackendSelector(t *testing.T) {
	clearMuxHost(t)
	cases := map[string]any{
		"tmux":    tmux{},
		"zellij":  zellij{},
		"process": none{},
		"none":    none{},
		"":        tmux{},
		"unknown": tmux{},
	}
	for name, want := range cases {
		got := New(name)
		if wantType, gotType := typeName(want), typeName(got); wantType != gotType {
			t.Errorf("New(%q) = %s, want %s", name, gotType, wantType)
		}
	}
}

func TestNewDefaultsToTmux(t *testing.T) {
	clearMuxHost(t)
	t.Setenv("AX_CONFIG", filepath.Join(t.TempDir(), "absent.toml"))
	if _, ok := New("").(tmux); !ok {
		t.Fatalf("New(empty) = %T, want tmux", New(""))
	}
}

func typeName(v any) string {
	switch v.(type) {
	case tmux:
		return "tmux"
	case zellij:
		return "zellij"
	case none:
		return "none"
	default:
		return "?"
	}
}
