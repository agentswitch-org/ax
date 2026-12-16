package app

import (
	"slices"
	"testing"

	"github.com/agentswitch-org/ax/internal/service"
	"github.com/agentswitch-org/ax/internal/session"
)

func TestRemoteForkDirCandidatesAndBrowse(t *testing.T) {
	check := service.HostCheckResult{
		Host:       "worker-b",
		Online:     true,
		Home:       "/home/worker",
		RecentDirs: []string{"/home/worker/other"},
		RecentDirsByHarness: map[string][]string{
			"pi": {"/home/worker/work"},
		},
	}
	sessions := []session.Session{
		{Details: session.Details{Harness: "codex", Dir: "/Users/local/repo"}},
		{Host: "worker-a", Details: session.Details{Harness: "pi", Dir: "/home/worker/projects"}},
		{Host: "worker-b", Details: session.Details{Harness: "codex", Dir: "/home/worker/code"}},
	}
	got := remoteForkDirCandidates("worker-b", "local", "/Users/local/repo", "pi", check, sessions)
	want := []string{"/home/worker/work", "/home/worker", "/home/worker/other", "/home/worker/code"}
	if !slices.Equal(got, want) {
		t.Fatalf("remoteForkDirCandidates = %q, want %q", got, want)
	}

	cache := map[string][]string{}
	fetches := 0
	fetch := func(prefix string) []string {
		fetches++
		if prefix == "/home/worker/" {
			return []string{"/home/worker/work", "/home/worker/docs"}
		}
		return nil
	}
	b1 := browseRemoteForkDirs("/home/worker/d", got, cache, fetch)
	b2 := browseRemoteForkDirs("/home/worker/do", got, cache, fetch)
	if fetches != 1 {
		t.Fatalf("expected cached remote browse (1 fetch), got %d", fetches)
	}
	if !slices.Contains(b1, "/home/worker/docs") || !slices.Contains(b2, "/home/worker/docs") {
		t.Fatalf("expected remote subdir in browse results: b1=%q b2=%q", b1, b2)
	}
}

func TestForkModelCandidatesScopedToDestHostAndHarness(t *testing.T) {
	src := session.Session{
		Host:    "worker-a",
		Details: session.Details{Harness: "codex", Model: "deepseek-lab-custom"},
	}
	check := service.HostCheckResult{
		Host:   "worker-b",
		Online: true,
		RecentModelsByHarness: map[string][]string{
			"pi":    {"qwen4-worker-b", "unknown"},
			"codex": {"gpt-worker-b"},
		},
	}
	sessions := []session.Session{
		{Details: session.Details{Harness: "pi", Model: "local-mac-model"}},
		{Host: "worker-a", Details: session.Details{Harness: "pi", Model: "worker-a-model"}},
		{Host: "worker-b", Details: session.Details{Harness: "pi", Model: "unknown"}},
		{Host: "worker-b", Details: session.Details{Harness: "pi", Model: "ax-import"}},
		{Host: "worker-b", Details: session.Details{Harness: "pi", Model: "lab-extra-model"}},
	}
	got := forkModelCandidates("worker-b", "pi", src, false, check, sessions)
	want := []string{"qwen4-worker-b", "lab-extra-model"}
	if !slices.Equal(got, want) {
		t.Fatalf("forkModelCandidates = %q, want %q", got, want)
	}

	same := forkModelCandidates("worker-a", "codex", src, true, service.HostCheckResult{}, sessions)
	if !slices.Equal(same, []string{"deepseek-lab-custom"}) {
		t.Fatalf("same host+harness models = %q, want [deepseek-lab-custom]", same)
	}
}
