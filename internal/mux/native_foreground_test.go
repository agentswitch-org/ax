//go:build darwin || linux

package mux

import (
	"encoding/json"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestNativeForegroundTmux(t *testing.T) {
	p := Pane{ID: "%4", rootPID: 98, PID: 105, TTY: "/dev/ttys002", Location: Location{Instance: "20:30", SessionID: "$1", WindowID: "@3"}}
	row := "20:30\t$1\t@3\t%4\t98\t/dev/ttys002\t0\t0\n"
	viewer := "20:30\t$2\t@3\t%4\t98\t/dev/ttys002\t0\t1\n"
	if !sameTmuxPane(row+viewer, p) {
		t.Fatal("a hidden viewer obscured the authoritative Target")
	}
	for _, bad := range []string{viewer, row + row, strings.Replace(row, "20:30", "20:31", 1), strings.Replace(row, "$1", "$9", 1), strings.Replace(row, "@3", "@7", 1), strings.Replace(row, "98", "105", 1), strings.Replace(row, "002", "004", 1), strings.Replace(row, "\t0\t", "\t1\t", 1)} {
		if sameTmuxPane(bad, p) {
			t.Errorf("accepted ambiguous or replaced Target: %q", bad)
		}
	}
}

func TestNativeForegroundHerdr(t *testing.T) {
	sock := filepath.Join(t.TempDir(), "h")
	listener, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	p := Pane{ID: "h4", PID: os.Getpid(), Location: Location{Instance: sock, SessionID: "ws", WindowID: "tab"}}
	m := newCompositeMembers([]compositeMember{{name: "herdr", backend: herdr{socket: sock}}})
	p = wrapCompositePane("herdr", p)
	for _, tc := range []struct {
		name, tab, processes string
		want                 bool
	}{
		{"one foreground", "tab", fmt.Sprintf(`{"pid":%d}`, p.PID), true},
		{"shell only", "tab", "", false},
		{"other process", "tab", `{"pid":1}`, false},
		{"ambiguous", "tab", fmt.Sprintf(`{"pid":%d},{"pid":1}`, p.PID), false},
		{"other Target", "moved", fmt.Sprintf(`{"pid":%d}`, p.PID), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			go func() {
				for _, result := range []string{
					fmt.Sprintf(`{"snapshot":{"panes":[{"workspace_id":"ws","tab_id":%q,"pane_id":"h4"}]}}`, tc.tab),
					fmt.Sprintf(`{"process_info":{"shell_pid":%d,"foreground_processes":[%s]}}`, p.PID, tc.processes),
				} {
					conn, err := listener.Accept()
					if err != nil {
						return
					}
					var req struct{ Method string }
					if json.NewDecoder(conn).Decode(&req) == nil {
						fmt.Fprintf(conn, `{"id":"ax","result":%s}`, result)
					}
					conn.Close()
					if tc.tab != "tab" {
						return
					}
				}
			}()
			if _, ok := ObserveForeground(t.Context(), m, p); ok != tc.want {
				t.Fatalf("native foreground = %v", ok)
			}
		})
	}
	p.ID = "tmux::h4"
	if _, ok := ObserveForeground(t.Context(), m, p); ok {
		t.Fatal("accepted a different composite member")
	}
}

func TestNativeForegroundRequiresNativeEvidence(t *testing.T) {
	p := Pane{ID: "name/terminal_2", Agent: "omp", Cmd: "omp", PID: os.Getpid(), Location: Location{Instance: "instance", SessionID: "name", WindowID: "4"}}
	for _, m := range []Multiplexer{zellij{}, &probedZellij{}, ternMux{}, &probedTern{}} {
		if _, ok := ObserveForeground(t.Context(), m, p); ok {
			t.Errorf("accepted generic foreground for %T", m)
		}
	}
}
