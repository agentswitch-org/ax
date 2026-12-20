package build

import (
	"runtime/debug"
	"testing"
)

func TestGoInstallIsNotAReleaseArchive(t *testing.T) {
	oldVersion, oldDistribution := Version, Distribution
	t.Cleanup(func() { Version, Distribution = oldVersion, oldDistribution })
	Version, Distribution = "dev", "source"
	applyInfo(&debug.BuildInfo{Main: debug.Module{Path: "github.com/agentswitch-org/ax", Version: "v1.2.3", Sum: "h1:example"}})
	if Display() != "v1.2.3" || Distribution != "go" {
		t.Fatalf("module identity: %s %s", Display(), Distribution)
	}
}

func TestBuildIdentity(t *testing.T) {
	oldVersion, oldCommit, oldDate := Version, Commit, Date
	t.Cleanup(func() { Version, Commit, Date = oldVersion, oldCommit, oldDate })
	for _, tc := range []struct{ injected, module, want string }{
		{"dev", "v0.1.7", "0.1.7"},
		{"dev", "(devel)", "dev"},
		{"0.1.7-local", "v0.1.6", "0.1.7-local"},
	} {
		Version, Commit, Date = tc.injected, "", ""
		applyInfo(&debug.BuildInfo{Main: debug.Module{Version: tc.module}, Settings: []debug.BuildSetting{
			{Key: "vcs.revision", Value: "0123456789abcdef"},
			{Key: "vcs.time", Value: "2026-12-07T12:00:00Z"},
			{Key: "vcs.modified", Value: "true"},
		}})
		if Version != tc.want || Commit != "0123456789ab-dirty" || Date != "" {
			t.Fatalf("identity = %q %q %q", Version, Commit, Date)
		}
	}
}
