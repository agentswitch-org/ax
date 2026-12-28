package service

import (
	"slices"
	"strings"
	"testing"

	"github.com/agentswitch-org/ax/internal/mux"
)

func TestBuildTmuxViewerArgv(t *testing.T) {
	const sock = "/tmp/tmux-501/default" // portable-ok: Unix tmux argv fixture
	argv := buildTmuxViewerArgv("/usr/bin/tmux", sock, "$3", "@7", "%12", false)
	if argv[0] != "/usr/bin/tmux" || argv[1] != "-S" || argv[2] != sock {
		t.Fatalf("unexpected socket prefix: %v", argv)
	}
	joined := strings.Join(argv, " ")
	for _, want := range []string{
		"new-session -d -s ax-web-",
		"; set-option -t =" + argv[6] + ": destroy-unattached on",
		"; set-option -t =" + argv[6] + ": mouse on",
		"; link-window -k -s $3:@7 -t =" + argv[6] + ":^",
		"; select-pane -t =" + argv[6] + ":@7.%12",
		"; attach-session -E -t =" + argv[6],
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("expected %q in %q", want, joined)
		}
	}
	if strings.Contains(joined, "status off") {
		t.Fatalf("unexpected status off when hideStatus=false: %q", joined)
	}

	// Hide status option scoped only to the temporary viewer session.
	argvHidden := buildTmuxViewerArgv("/usr/bin/tmux", "", "$3", "@7", "%12", true)
	if !strings.Contains(strings.Join(argvHidden, " "), "; set-option -t ="+argvHidden[4]+": status off") {
		t.Fatalf("expected status off in %v", argvHidden)
	}

	// Without socket or pane ID.
	argv2 := buildTmuxViewerArgv("tmux", "", "$1", "@2", "", false)
	if slices.Contains(argv2, "-S") || slices.Contains(argv2, "select-pane") {
		t.Fatalf("unexpected flags in %v", argv2)
	}
}

func TestFindLaunchedPaneMatchesTagBeforeTranscriptExists(t *testing.T) {
	inv := &mux.Inventory{
		Panes: []mux.Pane{{
			ID:       "%42",
			Tag:      "launch-uuid-1234",
			Cmd:      "codex",
			Location: mux.Location{SessionID: "$1", WindowID: "@5", Session: "work", Window: "codex"},
		}},
	}
	p, ok := findLaunchedPane(inv, "launch-uuid-1234")
	if !ok || p.ID != "%42" {
		t.Fatalf("expected tagged pane %%42, got ok=%v pane=%+v", ok, p)
	}
	// Still matches by tag when pane ID is composite-prefixed, while rejecting
	// raw pane IDs (%42) so Session lookups never cross into untagged shells.
	inv.Panes[0].ID = "tmux::%42"
	p, ok = findLaunchedPane(inv, "launch-uuid-1234")
	if !ok || p.ID != "tmux::%42" {
		t.Fatalf("expected tagged composite pane match, got ok=%v pane=%+v", ok, p)
	}
	if _, rawOK := findLaunchedPane(inv, "%42"); rawOK {
		t.Fatalf("raw pane ID %%42 must not match Session lookup")
	}
}

func TestStripCompositePrefix(t *testing.T) {
	if got := stripCompositePrefix("tmux::%4"); got != "%4" {
		t.Fatalf("got %q, want %%4", got)
	}
	if got := stripCompositePrefix("%4"); got != "%4" {
		t.Fatalf("got %q, want %%4", got)
	}
}

func TestRemoteCmdSeparatesBinFromArgs(t *testing.T) {
	cmd := remoteCmd{bin: "ssh", args: []string{"-t", "worker-a", "'ax' 'attach' 's1'"}}
	argv := cmd.argv()
	if cmd.bin != "ssh" || len(argv) != 4 || argv[0] != "ssh" || argv[3] != "'ax' 'attach' 's1'" {
		t.Fatalf("unexpected remoteCmd argv: %+v -> %q", cmd, argv)
	}
}
