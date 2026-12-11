package app

import (
	"context"
	"slices"
	"testing"

	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/session"
)

func TestSSHAttachRequiresUnambiguousPane(t *testing.T) {
	s := session.Session{Details: session.Details{ID: "chat", Dir: "/project", Harness: "codex"}}
	pane := mux.Pane{ID: "%7", PID: 42, SessionID: s.ID}
	for _, tc := range []struct {
		name   string
		panes  []mux.Pane
		pid    int
		want   string
		refuse bool
	}{
		{"stopped", nil, 0, "", false},
		{"exact identity", []mux.Pane{pane}, 0, "%7", false},
		{"tracked identity", []mux.Pane{pane}, 42, "%7", false},
		{"tracked pane without tag", []mux.Pane{{ID: "%9", PID: 42}}, 42, "%9", false},
		{"different process", []mux.Pane{pane}, 43, "", true},
		{"different tag", []mux.Pane{{ID: "%9", PID: 42, SessionID: "other"}}, 42, "", true},
		{"two matching panes", []mux.Pane{pane, {ID: "%9", SessionID: s.ID}}, 0, "", true},
		{"linked window", []mux.Pane{pane, pane}, 42, "%7", false},
		{"live outside visible panes", nil, 42, "", true},
		{"unidentified native harness in project", []mux.Pane{{ID: "%9", Cmd: "codex", Cwd: s.Dir}}, 0, "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := sshPane(tc.panes, s, tc.pid)
			if got != tc.want || (err != nil) != tc.refuse {
				t.Fatalf("target=%q err=%v", got, err)
			}
		})
	}
}

func TestHostQualifiedPreviewUsesReadTransport(t *testing.T) {
	writeAppCfg(t, "[[host]]\nname='fixture'\ntransport='ssh fixture'\nshell='posix'\n")
	old := runRemoteCommand
	t.Cleanup(func() { runRemoteCommand = old })
	calls := 0
	runRemoteCommand = func(_ context.Context, prog string, args []string) error {
		calls++
		if prog != "ssh" || slices.Contains(args, "-t") || !slices.Contains(args, "BatchMode=yes") || !slices.Contains(args, "'preview'") || args[len(args)-1] != "'chat'" {
			t.Fatalf("unexpected remote preview: %s %q", prog, args)
		}
		return nil
	}
	App{}.Preview([]string{"fixture/chat"})
	if calls != 1 {
		t.Fatalf("transport called %d times", calls)
	}
}
