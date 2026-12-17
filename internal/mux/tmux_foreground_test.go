package mux

import "testing"

func TestForegroundClient(t *testing.T) {
	oldArgv := processArgvFn
	t.Cleanup(func() { processArgvFn = oldArgv })
	const route = "ssh -t box '/worker/ax' 'attach' 'abc'"
	for _, tc := range []struct {
		desc, cmd, ps, name string
		argv                map[int][]string
	}{
		{"shell wrapping SSH", "bash", "1 1 1 /bin/sh -c " + route + "\n2 1 1 " + route + " '--args' ''", "ssh", map[int][]string{2: {"ssh", "-t", "box", "'/worker/ax' 'attach' 'abc' '--args' ''"}}},
		{"BSD flattened SSH fails closed", "bash", "2 1 1 " + route, "", nil},
		{"different host", "bash", "2 1 1 ssh -t other '/worker/ax' 'attach' 'abc'", "", map[int][]string{2: {"ssh", "-t", "other", "'/worker/ax' 'attach' 'abc'"}}},
		{"different session", "ssh", "2 1 1 ssh -t box '/worker/ax' 'attach' 'abcd'", "", map[int][]string{2: {"ssh", "-t", "box", "'/worker/ax' 'attach' 'abcd'"}}},
		{"background", "bash", "2 1 3 " + route, "", map[int][]string{2: {"ssh", "-t", "box", "'/worker/ax' 'attach' 'abc'"}}},
		{"two processes", "bash", "2 1 1 " + route + "\n3 1 1 " + route, "", map[int][]string{2: {"ssh", "-t", "box", "'/worker/ax' 'attach' 'abc'"}, 3: {"ssh", "-t", "box", "'/worker/ax' 'attach' 'abc'"}}},
		{"only wrapper remains", "bash", "1 1 1 /bin/sh -c " + route, "", nil},
		{"versioned muse", "muse-bin-1.4.28", "2 2 2 /home/me/.local/bin/muse-bin-1.4.28-R10562.1", "muse", nil},
		{"unrelated binary", "muse-bin-1.4.28", "2 2 2 /bin/muse-bin-1.4.28-test", "", nil},
		{"node harness", "node", "2 2 2 node /somewhere/pi", "pi", nil},
		{"Pi process title", "node", "2 2 2 pi", "pi", nil},
		{"native Pi", "pi", "2 2 2 pi", "pi", nil},
		{"background Pi", "node", "2 2 3 pi", "", nil},
		{"ambiguous Pi", "node", "2 2 2 pi\n3 2 2 pi", "", nil},
	} {
		t.Run(tc.desc, func(t *testing.T) {
			processArgvFn = func(pid int) []string {
				if tc.argv != nil {
					return tc.argv[pid]
				}
				return nil
			}
			pid, name := foregroundClient(tc.ps, tc.cmd, map[string]bool{"pi": true}, route)
			if name != tc.name || (name != "" && pid != 2) {
				t.Fatalf("got pid=%d agent=%q", pid, name)
			}
		})
	}
}

func TestTmuxMoveFollowsWindowIdentityNotName(t *testing.T) {
	a := Location{Instance: "server", Session: "agentswitch", SessionID: "$1", Window: "worker-a", WindowID: "@6"}
	b := a
	b.Session, b.SessionID = "Lab", "$3"
	other := a
	other.Instance = "old-server"
	saved := map[string]LocationRecord{a.Key(): {Location: a, Agents: []string{"old"}, Latest: []string{"old"}}, other.Key(): {Location: other}}
	both := map[string]LocationRecord{a.Key(): {Location: a}, b.Key(): {Location: b}}
	if followMovedWindows(saved, both) {
		t.Fatal("removed a live linked target")
	}
	delete(both, a.Key())
	if !followMovedWindows(saved, both) {
		t.Fatal("did not follow the move")
	}
	if _, ok := saved[a.Key()]; ok || saved[b.Key()].Latest[0] != "old" || saved[other.Key()].Location != other {
		t.Fatal(saved)
	}
}

func TestNormalizeTTYNameAndBatchRow(t *testing.T) {
	cases := []struct{ a, b string }{
		{"/dev/ttys001", "s001"},
		{"ttys001", "s001"},
		{"/dev/pts/12", "pts/12"},
		{"/dev/tty1", "1"},
	}
	for _, tc := range cases {
		if normalizeTTYName(tc.a) != normalizeTTYName(tc.b) {
			t.Errorf("normalizeTTYName(%q) = %q != normalizeTTYName(%q) = %q", tc.a, normalizeTTYName(tc.a), tc.b, normalizeTTYName(tc.b))
		}
	}
	f := batchTTYRow.FindStringSubmatch("s001   12345  12345  12345 /usr/local/bin/codex --yolo")
	if f == nil || f[1] != "s001" || f[2] != "12345" || f[3] != "12345" || f[4] != "12345" || f[5] != "/usr/local/bin/codex --yolo" {
		t.Fatalf("unexpected batchTTYRow match: %#v", f)
	}
}
