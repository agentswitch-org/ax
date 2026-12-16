package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/agentswitch-org/ax/internal/serve"
)

func TestRunServeHashPasswordPiped(t *testing.T) {
	var stdout, stderr bytes.Buffer
	code := runServeHashPassword(nil, strings.NewReader("homelab-secret-42\n"), &stdout, &stderr)
	if code != 0 {
		t.Fatalf("runServeHashPassword exit=%d stderr=%s", code, stderr.String())
	}
	hash := strings.TrimSpace(stdout.String())
	if !strings.HasPrefix(hash, "pbkdf2-sha256$") {
		t.Fatalf("unexpected hash format: %q", hash)
	}
	if !serve.VerifyPassword("homelab-secret-42", hash) {
		t.Fatalf("VerifyPassword rejected generated hash")
	}
	if serve.VerifyPassword("wrong", hash) {
		t.Fatalf("VerifyPassword accepted wrong password")
	}
}

func TestReachableServeURLs(t *testing.T) {
	urls := reachableServeURLs("0.0.0.0:7742", "https://ax.example.com/")
	if len(urls) < 2 || urls[0] != "https://ax.example.com" {
		t.Fatalf("expected public_url first, got %v", urls)
	}
	for _, u := range urls {
		if strings.Contains(u, "0.0.0.0") {
			t.Fatalf("wildcard 0.0.0.0 leaked into reachable URLs: %v", urls)
		}
	}
	if urls[len(urls)-1] != "http://127.0.0.1:7742" {
		t.Fatalf("expected loopback fallback at end, got %v", urls)
	}

	direct := reachableServeURLs("127.0.0.1:7742", "")
	if len(direct) != 1 || direct[0] != "http://127.0.0.1:7742" {
		t.Fatalf("unexpected direct URLs: %v", direct)
	}
}

func TestRunServeRejectsTokenAuthFalseWithoutOtherProviders(t *testing.T) {
	cfgPath := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(cfgPath, []byte("auto_stores=false\n[server]\ntoken_auth = false\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AX_CONFIG", cfgPath)
	// Even with an inherited AX_SERVE_TOKEN env var, token_auth = false MUST fail closed.
	t.Setenv("AX_SERVE_TOKEN", "inherited-env-secret-must-be-ignored")
	t.Setenv("XDG_STATE_HOME", t.TempDir())

	var stdout, stderr bytes.Buffer
	code := runServeCommand(nil, &stdout, &stderr)
	if code != 2 {
		t.Fatalf("exit=%d want 2; stderr=%s", code, stderr.String())
	}
	if !strings.Contains(stderr.String(), "token_auth = false") {
		t.Fatalf("expected clear error message, got %q", stderr.String())
	}
}
