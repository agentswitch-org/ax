package view

import (
	"testing"

	"github.com/agentswitch-org/ax/internal/session"
)

func TestWindowTitle(t *testing.T) {
	cases := []struct {
		name string
		s    session.Session
		want string
	}{
		{"local, no group", session.Session{Details: session.Details{Dir: "/home/x/proj", Harness: "claude"}}, "proj·claude"},
		{"trailing slash trimmed", session.Session{Details: session.Details{Dir: "/home/x/proj/", Harness: "claude"}}, "proj·claude"},
		{"remote host prefixed", session.Session{Details: session.Details{Dir: "/home/x/proj", Harness: "claude"}, Host: "vm"}, "vm:proj·claude"},
		{"group folded in", session.Session{Details: session.Details{Dir: "/home/x/proj", Harness: "claude", Group: "run1"}}, "run1/proj·claude"},
		{"group and host both fold in", session.Session{Details: session.Details{Dir: "/home/x/proj", Harness: "claude", Group: "run1"}, Host: "vm"}, "run1/vm:proj·claude"},
	}
	for _, c := range cases {
		if got := WindowTitle(c.s, "zellij"); got != c.want {
			t.Errorf("%s: WindowTitle = %q, want %q", c.name, got, c.want)
		}
	}
}

func TestTmuxWindowTitle(t *testing.T) {
	for _, tc := range []struct{ dir, name, want string }{
		{"/work/infra/", "", "infra-codex"},
		{`C:\work\infra`, "", "infra-codex"},
		{"", "", "codex"},
		{"/", "", "codex"},
		{"", "deploy-config", "deploy-config"},
		{"/work/infra", "review_#{pid}", "review_#{pid}"},
		{"/work/infra", "ship\nconfig", "ship config"},
	} {
		s := session.Session{Details: session.Details{Dir: tc.dir, Harness: "codex", Name: tc.name, Title: "first prompt"}}
		if got := WindowTitle(s, "tmux"); got != tc.want {
			t.Errorf("dir %q, name %q: got %q, want %q", tc.dir, tc.name, got, tc.want)
		}
	}
}
