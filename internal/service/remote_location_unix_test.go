//go:build darwin || linux

package service

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/wire"
)

func installFakeTmuxForRemoteTest(t *testing.T) string {
	t.Helper()
	binDir := t.TempDir()
	logFile := filepath.Join(binDir, "tmux.log")
	sockPath := filepath.Join(binDir, "sock")
	script := `#!/bin/sh
echo "$*" >> "` + logFile + `"
case "$*" in
  *"new-session"*)
    printf '123:456\t$9\tcreated-sess\t@9\tshell\n'
    exit 0
    ;;
  *"new-window"*)
    printf '123:456\t$1\twork\t@8\tchild-win\n'
    exit 0
    ;;
  *"display-message"*'$1:@1'*|*"display-message"*'$1:'*|*"display-message"*'$1'*)
    printf '123:456\t$1\twork\t@1\tapi\n'
    exit 0
    ;;
  *"display-message"*'$2:@2'*|*"display-message"*'$2:'*|*"display-message"*'$2'*)
    printf '123:456\t$2\tother\t@2\tweb\n'
    exit 0
    ;;
  *"list-panes"*)
    printf '123:456\t$1\tapi\t%%1\twork\t0\t0\t@1\t\tzsh\t` + binDir + `\t100\t0\t/dev/ttys001\tzsh\t\t` + sockPath + `\t100x30,0,0,1:0:1\t1\tapi\t0\t\n'
    printf '123:456\t$2\tweb\t%%2\tother\t0\t0\t@2\t\tzsh\t` + binDir + `\t101\t0\t/dev/ttys002\tzsh\t\t` + sockPath + `\t100x30,0,0,2:0:1\t1\tweb\t0\t\n'
    exit 0
    ;;
  *"list-sessions"*)
    printf '$1\twork\n$2\tother\n'
    exit 0
    ;;
  *"rename-window"*|*"rename-session"*|*"move-window"*|*"swap-window"*|*"unlink-window"*|*"kill-session"*|*"select-window"*|*"select-pane"*|*"switch-client"*)
    exit 0
    ;;
  *)
    exit 0
    ;;
esac
`
	if err := os.WriteFile(filepath.Join(binDir, "tmux"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("TMUX", sockPath+",123,0")
	t.Setenv("TMUX_PANE", "%1")
	return logFile
}

func TestRemoteLocationAllVerbsRealTmuxRelayAndSSH(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("AX_CONFIG", filepath.Join(t.TempDir(), "config.toml"))
	logFile := installFakeTmuxForRemoteTest(t)

	peerSvc := New(Options{
		LocalOnly: true,
		Mux:       mux.New("tmux"),
		LoadConfig: func() (config.Config, error) {
			cfg := config.Default()
			cfg.NodeID = "tmux-peer-node"
			cfg.Mux = "tmux"
			return cfg, nil
		},
		IndexSessions: func(config.Config) []session.Session { return nil },
	})

	gwSvc := New(Options{
		Mux: mux.New("none"),
		LoadConfig: func() (config.Config, error) {
			cfg := config.Default()
			cfg.NodeID = "gw-tmux-node"
			cfg.Mux = "none"
			cfg.Hosts = []config.Host{{Name: "ssh-tmux", Transport: "ssh ssh-tmux"}}
			return cfg, nil
		},
		IndexSessions: func(config.Config) []session.Session { return nil },
		FetchPeer: func(ctx context.Context, _ config.Host) (wire.Report, error) {
			return peerSvc.BuildLocalReport(ctx)
		},
	})

	rep, err := peerSvc.BuildLocalReport(t.Context())
	if err != nil {
		t.Fatalf("BuildLocalReport: %v", err)
	}
	attachTestRelayPeer(t, gwSvc, "relay-tmux", "tmux-peer-node", *rep.Capability, rep, peerServiceRPCHandler(peerSvc))

	setRemoteHostExecStdinForTest(t, func(ctx context.Context, _ []string, data []byte) ([]byte, error) {
		var out bytes.Buffer
		if err := peerSvc.ServeLocationAction(ctx, bytes.NewReader(data), &out); err != nil {
			return nil, err
		}
		return out.Bytes(), nil
	})
	defer gwSvc.peers.refreshes.Wait()

	for _, host := range []string{"relay-tmux", "ssh-tmux"} {
		t.Run(host, func(t *testing.T) {
			// Create top-level session.
			top, err := gwSvc.CreateLocationOnHost(t.Context(), host, mux.Location{}, "created-sess")
			if err != nil {
				t.Fatalf("create top-level: %v", err)
			}
			if top.Instance != host+"::123:456" || top.SessionID != "$9" || top.WindowID != "" {
				t.Fatalf("unexpected top-level created: %+v", top)
			}

			// Create child window under verified parent.
			parent := mux.Location{Instance: host + "::123:456", SessionID: "$1", Session: "work"}
			child, err := gwSvc.CreateLocationOnHost(t.Context(), host, parent, "child-win")
			if err != nil {
				t.Fatalf("create child: %v", err)
			}
			if child.Instance != host+"::123:456" || child.SessionID != "$1" || child.WindowID != "@8" {
				t.Fatalf("unexpected child created: %+v", child)
			}

			// Rename, move, swap, close, focus via ChangeLocationOnHost and direct ChangeLocation.
			src := mux.Location{Instance: host + "::123:456", SessionID: "$1", Session: "work", WindowID: "@1", Window: "api"}
			dstParent := mux.Location{Instance: host + "::123:456", SessionID: "$2", Session: "other"}
			dstWin := mux.Location{Instance: host + "::123:456", SessionID: "$2", Session: "other", WindowID: "@2", Window: "web"}

			if err := gwSvc.ChangeLocationOnHost(t.Context(), host, "", src, "rename", "api-v2", mux.Location{}); err != nil {
				t.Fatalf("rename: %v", err)
			}
			if err := gwSvc.ChangeLocationOnHost(t.Context(), host, "", src, "move", "", dstParent); err != nil {
				t.Fatalf("move: %v", err)
			}
			if err := gwSvc.ChangeLocationOnHost(t.Context(), host, "", src, "swap", "", dstWin); err != nil {
				t.Fatalf("swap: %v", err)
			}
			if err := gwSvc.ChangeLocation(t.Context(), "", src, "close", "", mux.Location{}); err != nil {
				t.Fatalf("direct ChangeLocation close: %v", err)
			}
			if err := gwSvc.ChangeLocationOnHost(t.Context(), host, "", src, "focus", "", mux.Location{}); err != nil {
				t.Fatalf("focus: %v", err)
			}
		})
	}

	rawLog, err := os.ReadFile(logFile)
	if err != nil {
		t.Fatal(err)
	}
	logText := string(rawLog)
	for _, want := range []string{"new-session", "new-window", "rename-window", "move-window", "swap-window", "unlink-window"} {
		if !strings.Contains(logText, want) {
			t.Fatalf("expected tmux invocation %q in log:\n%s", want, logText)
		}
	}
}
