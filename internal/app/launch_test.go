package app

import (
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/session"
)

func TestSeedProjectLabelFromOrigin(t *testing.T) {
	dir := t.TempDir()
	initGitRepo(t, dir)
	if out, err := exec.Command("git", "-C", dir, "remote", "add", "origin", "git@github.com:acme/widgets.git").CombinedOutput(); err != nil {
		t.Fatalf("git remote add: %v: %s", err, out)
	}

	got := seedProjectLabel(nil, dir)
	if v := session.LabelValue(got, "project"); v != "widgets" {
		t.Fatalf("project = %q, want widgets: %v", v, got)
	}
}

func TestSeedProjectLabelFromToplevel(t *testing.T) {
	dir := t.TempDir()
	initGitRepo(t, dir)

	got := seedProjectLabel(nil, dir)
	want := filepath.Base(dir)
	if v := session.LabelValue(got, "project"); v != want {
		t.Fatalf("project = %q, want %q (toplevel base name): %v", v, want, got)
	}
}

func TestSeedProjectLabelNotGitRepo(t *testing.T) {
	dir := t.TempDir()

	got := seedProjectLabel(nil, dir)
	want := filepath.Base(dir)
	if v := session.LabelValue(got, "project"); v != want {
		t.Fatalf("project = %q, want %q (dir base name): %v", v, want, got)
	}
}

func TestSeedProjectLabelDoesNotOverride(t *testing.T) {
	dir := t.TempDir()
	initGitRepo(t, dir)
	if out, err := exec.Command("git", "-C", dir, "remote", "add", "origin", "git@github.com:acme/widgets.git").CombinedOutput(); err != nil {
		t.Fatalf("git remote add: %v: %s", err, out)
	}

	inherited := seedProjectLabel(nil, dir)
	if session.LabelValue(inherited, "project") != "widgets" {
		t.Fatalf("setup: expected seed to produce widgets, got %v", inherited)
	}

	preset := []string{"project=blog"}
	got := seedProjectLabel(preset, dir)
	if v := session.LabelValue(got, "project"); v != "blog" {
		t.Fatalf("seedProjectLabel overrode an existing project label: got %q, want blog: %v", v, got)
	}
	if len(got) != len(preset) {
		t.Fatalf("seedProjectLabel mutated the label set when project was already set: %v", got)
	}

	child := []string{"project=infra"}
	child = seedProjectLabel(child, dir)
	if v := session.LabelValue(child, "project"); v != "infra" {
		t.Fatalf("explicit --label did not win over the seeded project: got %q, want infra: %v", v, child)
	}
}

func TestMuxTargetFor(t *testing.T) {
	labels := []string{"project=agentswitch", "workstream=picker"}

	if got := muxTargetFor(labels, "off"); got != "" {
		t.Errorf("mux_group=off: target = %q, want \"\" (flat)", got)
	}
	if got := muxTargetFor(labels, ""); got != "" {
		t.Errorf("mux_group unset: target = %q, want \"\" (flat)", got)
	}

	if got := muxTargetFor(labels, "project"); got != "agentswitch" {
		t.Errorf("mux_group=project: target = %q, want agentswitch", got)
	}

	if got := muxTargetFor(labels, "workstream"); got != "picker" {
		t.Errorf("mux_group=workstream: target = %q, want picker", got)
	}

	if got := muxTargetFor([]string{"role=worker"}, "project"); got != "" {
		t.Errorf("mux_group=project with no project label: target = %q, want \"\" (flat)", got)
	}
	if got := muxTargetFor(nil, "project"); got != "" {
		t.Errorf("mux_group=project with no labels: target = %q, want \"\" (flat)", got)
	}
}

func TestYoloOverrideUsesConfiguredSkipPermissions(t *testing.T) {
	harnesses := append(config.Default().Harnesses,
		config.Harness{Name: "custom", Args: "--existing", SkipPermissions: "--trust-fixture"},
		config.Harness{Name: "claude", Format: "claude"},
		config.Harness{Name: "codex", Format: "codex"},
		config.Harness{Name: "pi", Format: "pi"},
	)
	for _, h := range harnesses {
		empty := ""
		captureStderr(t, func() {
			if got := *yoloOverride(h, &empty); got != h.SkipPermissions {
				t.Fatalf("%s: relaunch flags = %q, want configured %q", h.Name, got, h.SkipPermissions)
			}
		})
	}
}

func initGitRepo(t *testing.T, dir string) {
	t.Helper()
	if out, err := exec.Command("git", "-C", dir, "init").CombinedOutput(); err != nil {
		t.Fatalf("git init: %v: %s", err, out)
	}
}
