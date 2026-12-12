package app

import (
	"slices"
	"testing"

	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/live"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/shell"
)

func TestPermissionPlans(t *testing.T) {
	hs := harnessByName(config.Default().Harnesses)
	for _, name := range []string{"grok", "claude", "codex", "antigravity"} {
		t.Run(name, func(t *testing.T) {
			h := hs[name]
			h.Args = h.SkipPermissions // E's configured default must not leak into Off
			s := session.Session{Details: session.Details{Harness: name, ID: "conversation", Dir: t.TempDir()}, File: "session file"}
			empty := ""
			base := resumeArgv(h, s, &empty)
			for _, mode := range []string{"on", "off"} {
				plan, flags, err := permissionPlan(h, s, mode)
				if err != nil {
					t.Fatal(err)
				}
				words, err := shell.Split(flags)
				if err != nil || !slices.Equal(plan.Argv, append(slices.Clone(base), words...)) || (mode == "off" && slices.Contains(plan.Argv, h.SkipPermissions)) {
					t.Fatal(plan)
				}
				if !ordinaryModeLaunch(h, s, live.Entry{Cmd: nativeShellCommand(plan.Argv)}) {
					t.Fatal("can't switch back", mode, plan)
				}
			}
			if ordinaryModeLaunch(h, s, live.Entry{Cmd: nativeShellCommand(append(base, "--deny", "Edit"))}) {
				t.Fatal("would discard custom launch arguments")
			}
			s.Host = "remote"
			if _, _, err := permissionPlan(h, s, "on"); err == nil {
				t.Fatal("remote Session accepted")
			}
		})
	}
	for _, name := range []string{"pi", "opencode"} {
		if _, _, err := permissionPlan(hs[name], session.Session{Details: session.Details{Harness: name, ID: "id"}}, "on"); err == nil {
			t.Fatal(name)
		}
	}
}
