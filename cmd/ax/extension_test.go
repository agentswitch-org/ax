package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
)

func writeExtension(t *testing.T, dir, name string) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		p := filepath.Join(dir, name+".bat")
		if err := os.WriteFile(p, []byte("@echo hi\r\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		return p
	}
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte("#!/bin/sh\necho hi\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestExtensionEnv(t *testing.T) {
	got := extensionEnv([]string{"PATH=/bin", "HOME=/h"}, "/usr/local/bin/ax")
	if last := got[len(got)-1]; last != "AX=/usr/local/bin/ax" {
		t.Fatalf("want AX appended, got %q", last)
	}
	if len(got) != 3 {
		t.Fatalf("want 3 entries, got %d: %v", len(got), got)
	}

	got = extensionEnv([]string{"AX=/old/ax", "PATH=/bin"}, "/new/ax")
	n := 0
	for _, kv := range got {
		if kv == "AX=/new/ax" {
			n++
		}
		if kv == "AX=/old/ax" {
			t.Fatalf("stale AX survived: %v", got)
		}
	}
	if n != 1 {
		t.Fatalf("want exactly one AX=/new/ax, got %d: %v", n, got)
	}
}

func TestExtensionLookup(t *testing.T) {
	dir := t.TempDir()
	exe := writeExtension(t, dir, "ax-foo")

	plain := filepath.Join(dir, "ax-bar")
	if err := os.WriteFile(plain, []byte("not executable"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)

	if got, err := exec.LookPath("ax-foo"); err != nil || got != exe {
		t.Fatalf("want %q found, got %q err=%v", exe, got, err)
	}
	if _, err := exec.LookPath("ax-bar"); err == nil {
		t.Fatal("want non-executable ax-bar to miss")
	}
	if _, err := exec.LookPath("ax-nope"); err == nil {
		t.Fatal("want unknown verb to miss")
	}
}
