package main

import (
	"bytes"
	"fmt"
	"go/scanner"
	"go/token"
	"os/exec"
	"strings"
	"testing"
)

func requireGitWorkTree(t *testing.T) {
	t.Helper()
	out, err := exec.Command("git", "rev-parse", "--is-inside-work-tree").Output()
	if err != nil || strings.TrimSpace(string(out)) != "true" {
		t.Skip("requires a git work tree (source was exported without .git); the guard runs in CI checkouts")
	}
}

func repoRoot(t *testing.T) string {
	t.Helper()
	out, err := exec.Command("git", "rev-parse", "--show-toplevel").Output()
	if err != nil {
		t.Fatalf("git rev-parse --show-toplevel: %v", err)
	}
	return strings.TrimSpace(string(out))
}

func bannedInCode(src []byte, banned string) bool {
	var s scanner.Scanner
	fset := token.NewFileSet()
	f := fset.AddFile("", fset.Base(), len(src))
	s.Init(f, src, nil, 0)
	for {
		_, tok, lit := s.Scan()
		if tok == token.EOF {
			return false
		}
		if lit != "" && strings.Contains(strings.ToLower(lit), banned) {
			return true
		}
	}
}

func TestBannedInCodeIgnoresComments(t *testing.T) {
	banned := "coordin" + "ator"

	cases := []struct {
		name string
		src  string
		want bool
	}{
		{
			name: "line comment",
			src:  fmt.Sprintf("package p\n// the %s is a recipe\nvar X = 1\n", banned),
			want: false,
		},
		{
			name: "block comment",
			src:  fmt.Sprintf("package p\n/* about the %s */\nvar X = 1\n", banned),
			want: false,
		},
		{
			name: "identifier",
			src:  fmt.Sprintf("package p\nvar %sState = 1\n", banned),
			want: true,
		},
		{
			name: "string literal",
			src:  fmt.Sprintf("package p\nvar X = %q\n", "the "+banned),
			want: true,
		},
	}

	for _, tc := range cases {
		if got := bannedInCode([]byte(tc.src), banned); got != tc.want {
			t.Errorf("%s: bannedInCode = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestNoInternalArtifactsTracked(t *testing.T) {
	requireGitWorkTree(t)
	cmd := exec.Command("git", "ls-files")
	cmd.Dir = repoRoot(t)
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("git ls-files: %v", err)
	}

	patterns := []string{
		"CLAUDE.md",
		".claude.md",
		".claude/",
		".coordinator/",
	}

	var offenders []string
	for _, line := range bytes.Split(bytes.TrimSpace(out), []byte("\n")) {
		p := string(line)
		if p == "" {
			continue
		}
		for _, pat := range patterns {
			if matchesInternalPattern(p, pat) {
				offenders = append(offenders, p)
				break
			}
		}
	}

	if len(offenders) > 0 {
		t.Errorf("internal artifacts are tracked by git (run git rm --cached <path> and add to .gitignore):\n  %s",
			strings.Join(offenders, "\n  "))
	}
}

func matchesInternalPattern(p, pat string) bool {
	switch {
	case strings.HasSuffix(pat, "/"):
		return strings.HasPrefix(p, pat) || strings.Contains(p, "/"+pat)
	case strings.HasPrefix(pat, "."):

		return strings.HasSuffix(p, pat)
	case strings.Contains(pat, "/"):
		return p == pat || strings.HasSuffix(p, "/"+pat)
	default:

		return p == pat || strings.HasSuffix(p, "/"+pat)
	}
}
