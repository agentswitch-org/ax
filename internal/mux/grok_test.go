package mux

import "testing"

func TestGrokForegroundDetection(t *testing.T) {
	names := map[string]bool{"grok": true}
	for _, exe := range []string{"grok", "/cache/grok-1.0.106-macos-aarch64"} {
		pid, name := foregroundClient("11 11 11 "+exe, "grok-1.0.106-ma", names, "")
		if pid != 11 || name != "grok" {
			t.Fatal(pid, name)
		}
	}
	if _, name := foregroundClient("11 11 11 grok-helper", "grok-1.0.106-ma", names, ""); name != "" {
		t.Fatal(name)
	}
}
