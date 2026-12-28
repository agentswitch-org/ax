package app

import (
	"context"
	"os/exec"
	"slices"
	"testing"

	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/service"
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
		{"equivalent cwd", []mux.Pane{{ID: "%9", Cmd: "codex", Cwd: "/project/./"}}, 0, "", true},
		{"different cwd", []mux.Pane{{ID: "%9", Cmd: "codex", Cwd: "/project "}}, 0, "", false},
		{"unidentified interpreted harness in project", []mux.Pane{{ID: "%9", Cmd: "node", Agent: "codex", Cwd: s.Dir}}, 0, "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := service.SSHPane(tc.panes, s, tc.pid)
			if got != tc.want || (err != nil) != tc.refuse {
				t.Fatalf("target=%q err=%v", got, err)
			}
		})
	}
}

func TestSSHResumeRoute(t *testing.T) {
	h := config.Harness{Name: "codex", ResumeArgv: []string{"codex", "resume", "{id}"}}
	s := session.Session{Details: session.Details{ID: "chat", Harness: h.Name}}
	owner := mux.Pane{ID: "%7", SessionID: s.ID, PID: 42}
	for _, persist := range []bool{false, true} {
		argv, err := sshTmuxRoute("tmux", persist, []mux.Pane{owner}, 42, h, s, nil)
		if err != nil || !slices.Equal(argv, []string{"tmux", "attach-session", "-t", "%7"}) {
			t.Fatalf("live persist=%v: %q, %v", persist, argv, err)
		}
		if _, err := sshTmuxRoute("tmux", persist, nil, 42, h, s, nil); err == nil {
			t.Fatalf("unidentified live process allowed with persist=%v", persist)
		}
		argv, err = sshTmuxRoute("tmux", persist, []mux.Pane{{ID: "%8", SessionID: "other"}}, 0, h, s, nil)
		if err != nil || (!persist && len(argv) != 0) || (persist && (len(argv) < 3 || argv[1] != "new-session" || slices.Contains(argv, "-A"))) {
			t.Fatalf("stopped persist=%v: %q, %v", persist, argv, err)
		}
	}
}

func TestSSHTmuxMissingServerVsFailedInventory(t *testing.T) {
	for msg, want := range map[string]bool{
		"no server running on /tmp/tmux-1000/default\n":                            true,
		"error connecting to /tmp/tmux-1000/default (No such file or directory)\n": true,
		"error connecting to /tmp/tmux-1000/default (Permission denied)\n":         false,
		"server version is too old":                                                false,
	} {
		if got := noTmuxServer(&exec.ExitError{Stderr: []byte(msg)}); got != want {
			t.Fatalf("noTmuxServer(%q) = %v, want %v", msg, got, want)
		}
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

func TestTmuxAttachPaneArgvSelectsWindowAndPane(t *testing.T) {
	got := tmuxAttachPaneArgv("/usr/bin/tmux", "", "$4", "@8", "%8")
	want := []string{"/usr/bin/tmux", "select-window", "-t", "$4:@8", ";", "select-pane", "-t", "%8", ";", "attach-session", "-t", "$4"}
	if !slices.Equal(got, want) {
		t.Fatalf("got %q, want %q", got, want)
	}
	const sock = "/tmp/tmux-1000/default" // portable-ok: remote tmux argv
	gotSock := tmuxAttachPaneArgv("/usr/bin/tmux", sock, "$4", "@8", "%8")
	wantSock := []string{"/usr/bin/tmux", "-S", sock, "select-window", "-t", "$4:@8", ";", "select-pane", "-t", "%8", ";", "attach-session", "-t", "$4"}
	if !slices.Equal(gotSock, wantSock) {
		t.Fatalf("got %q, want %q", gotSock, wantSock)
	}
	gotFallback := tmuxAttachPaneArgv("/usr/bin/tmux", "", "", "", "%8")
	wantFallback := []string{"/usr/bin/tmux", "attach-session", "-t", "%8"}
	if !slices.Equal(gotFallback, wantFallback) {
		t.Fatalf("got %q, want %q", gotFallback, wantFallback)
	}
}
