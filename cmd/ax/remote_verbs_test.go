package main

import (
	"bytes"
	"path/filepath"
	"strings"
	"testing"

	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/mux"
)

func TestHasLeadingFlag(t *testing.T) {
	cases := []struct {
		args []string
		want bool
	}{
		{[]string{"--detach", "--dir", "/tmp", "codex"}, true},
		{[]string{"--dir", "/tmp", "--detach", "codex"}, true},
		{[]string{"codex", "--detach"}, false},
		{[]string{"--", "--detach"}, false},
		{[]string{"--dir=/tmp", "codex"}, false},
	}
	for _, tc := range cases {
		if got := hasLeadingFlag(tc.args, "--detach"); got != tc.want {
			t.Fatalf("hasLeadingFlag(%v) = %v, want %v", tc.args, got, tc.want)
		}
	}
}

func TestDetachedRemoteVerbsValidation(t *testing.T) {
	cfg := config.Default()
	cfg.Mux = "none"
	m := mux.New("none")

	var out, errBuf bytes.Buffer
	if code := runDetachedNew(cfg, m, []string{"--detach"}, &out, &errBuf); code != 2 {
		t.Fatalf("runDetachedNew(missing args) = %d, want 2 (stderr=%q)", code, errBuf.String())
	}
	errBuf.Reset()
	if code := runDetachedNew(cfg, m, []string{"--detach", "--bogus", "codex"}, &out, &errBuf); code != 2 || !strings.Contains(errBuf.String(), "unknown flag") {
		t.Fatalf("runDetachedNew(unknown flag) = %d stderr=%q", code, errBuf.String())
	}

	errBuf.Reset()
	if code := runDetachedAttach(cfg, m, []string{"--detach"}, &out, &errBuf); code != 2 {
		t.Fatalf("runDetachedAttach(missing id) = %d, want 2 (stderr=%q)", code, errBuf.String())
	}
	errBuf.Reset()
	if code := runDetachedAttach(cfg, m, []string{"--detach", "one", "two"}, &out, &errBuf); code != 2 {
		t.Fatalf("runDetachedAttach(extra arg) = %d, want 2 (stderr=%q)", code, errBuf.String())
	}

	errBuf.Reset()
	if code := runPermissionsCommand(cfg, m, []string{"abc"}, &out, &errBuf); code != 2 {
		t.Fatalf("runPermissionsCommand(missing mode) = %d, want 2 (stderr=%q)", code, errBuf.String())
	}
	errBuf.Reset()
	if code := runPermissionsCommand(cfg, m, []string{"abc", "maybe"}, &out, &errBuf); code != 2 || !strings.Contains(errBuf.String(), `"on" or "off"`) {
		t.Fatalf("runPermissionsCommand(bad mode) = %d stderr=%q", code, errBuf.String())
	}

	// Conflicting --host vs host/id must fail with exit code 2.
	errBuf.Reset()
	if code := runDetachedAttach(cfg, m, []string{"--detach", "--host", "worker-a", "worker-b/abc"}, &out, &errBuf); code != 2 || !strings.Contains(errBuf.String(), "conflicting hosts") {
		t.Fatalf("runDetachedAttach(conflicting host) = %d stderr=%q", code, errBuf.String())
	}
	errBuf.Reset()
	if code := runPermissionsCommand(cfg, m, []string{"--host", "worker-a", "worker-b/abc", "on"}, &out, &errBuf); code != 2 || !strings.Contains(errBuf.String(), "conflicting hosts") {
		t.Fatalf("runPermissionsCommand(conflicting host) = %d stderr=%q", code, errBuf.String())
	}
	// --host local must resolve to local (not "local/<id>").
	if id, remote, err := resolveDetachedHostID("local", "abc-123"); err != nil || remote || id != "abc-123" {
		t.Fatalf("resolveDetachedHostID(local, abc-123) = (%q, %v, %v), want (abc-123, false, nil)", id, remote, err)
	}
	if _, _, err := resolveDetachedHostID("", "local/abc-123"); err == nil {
		t.Fatalf("resolveDetachedHostID(\"\", local/abc-123) should fail")
	}
}

func TestExampleDeployConfigsValid(t *testing.T) {
	for _, tc := range []struct {
		name     string
		relPath  string
		wantMux  string
		minHosts int
	}{
		{"k8s-gateway", filepath.Join("..", "..", "examples", "deploy", "k8s", "config.toml"), "none", 2},
		{"systemd-worker", filepath.Join("..", "..", "examples", "deploy", "systemd", "config.toml"), "tmux", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("AX_CONFIG", tc.relPath)
			cfg, err := config.Load()
			if err != nil {
				t.Fatalf("load %s config.toml: %v", tc.name, err)
			}
			if err := cfg.Server.Validate(); err != nil {
				t.Fatalf("validate %s [server] config: %v", tc.name, err)
			}
			if cfg.Mux != tc.wantMux {
				t.Fatalf("%s mux = %q, want %q", tc.name, cfg.Mux, tc.wantMux)
			}
			if len(cfg.Hosts) < tc.minHosts {
				t.Fatalf("%s hosts = %d, want >= %d", tc.name, len(cfg.Hosts), tc.minHosts)
			}
			if cfg.Server.SSO.HasHeader() {
				t.Fatalf("%s default config must not enable trusted-header SSO out of the box", tc.name)
			}
			for _, h := range cfg.Hosts {
				if !strings.Contains(h.Transport, "StrictHostKeyChecking=yes") {
					t.Fatalf("host %q transport should enforce StrictHostKeyChecking=yes: %q", h.Name, h.Transport)
				}
			}
		})
	}
}

func TestHasAttachFlagBeforeAndAfterID(t *testing.T) {
	if !hasAttachFlag([]string{"--detach", "sess-1"}, "--detach") {
		t.Fatal("failed to detect --detach before ID")
	}
	if !hasAttachFlag([]string{"sess-1", "--detach"}, "--detach") {
		t.Fatal("failed to detect --detach after ID")
	}
	if hasAttachFlag([]string{"sess-1", "--args", "--detach"}, "--detach") {
		t.Fatal("--detach inside --args value must not trigger detached attach")
	}
	if hasAttachFlag([]string{"--", "--detach"}, "--detach") {
		t.Fatal("--detach after -- must not trigger detached attach")
	}
}
