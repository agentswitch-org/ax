//go:build unix

package muxkeys

import (
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/creack/pty"
)

func clearOuterMuxEnv(t *testing.T) {
	t.Helper()
	for _, k := range []string{
		"TMUX", "TMUX_PANE", "ZELLIJ", "ZELLIJ_SESSION_NAME", "ZELLIJ_PANE_ID",
		"HERDR_SOCKET", "HERDR_WINDOW", "HC_TERMINAL_ID",
		"TERM_PROGRAM", "REX_BLOCK", "REX_SERVER", "REX_CLIENT",
		"TERN_PANE_SOCKET", "TERN_WINDOW_KEY",
	} {
		t.Setenv(k, "")
	}
}

func TestTmuxPopupUsesConfiguredStateRoot(t *testing.T) {
	root := filepath.Join(t.TempDir(), "drafts with 'quote' and $spaces")
	t.Setenv("XDG_STATE_HOME", root)
	cmd := exec.Command("sh", "-c", tmuxPickerExec(`sh -c 'printf %s "$XDG_STATE_HOME"'`))
	cmd.Env = []string{"XDG_STATE_HOME=/old-server-root", "PATH=" + os.Getenv("PATH")}
	if got, err := cmd.Output(); err != nil || string(got) != root {
		t.Fatalf("popup state root = %q, error = %v; want %q", got, err, root)
	}
}

func TestTmuxRefreshOriginSessionIsolationAndErrors(t *testing.T) {
	const listKeysLine = "prefix\x1fc\x1f\x1f0\x1fnew-window\x1e"
	mockBody := `
cmd="$1"; shift
case "$cmd" in
  set-option) exit 0 ;;
  show-options)
    if [ "$*" = '-gqv @ax_binding_clients' ]; then
      printf '%s\n' "${MOCK_CLIENTS-|5000|}"
      exit 0
    fi
    echo "unexpected show-options: $*" >&2; exit 1
    ;;
  list-sessions)
    if [ "${MOCK_SERVER_ERR:-0}" = "1" ]; then
      echo "no server running on /tmp/fake" >&2; exit 1
    fi
    printf '$0\tC-a\tM-a\n$2\tC-x\tNone\n'
    exit 0
    ;;
  list-keys) printf '` + listKeysLine + `'; exit 0 ;;
  show-hooks) exit 0 ;;
  source-file) cat >/dev/null; exit 0 ;;
  *) echo "unexpected tmux command: $cmd $*" >&2; exit 1 ;;
esac
`
	setup := func(t *testing.T) string {
		t.Helper()
		clearOuterMuxEnv(t)
		root := t.TempDir()
		t.Setenv("XDG_STATE_HOME", root)
		t.Setenv("AX_CONFIG", filepath.Join(root, "ax.toml"))
		if err := os.WriteFile(filepath.Join(root, "ax.toml"), []byte("mux_binding_history = true\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		binDir := t.TempDir()
		logFile := filepath.Join(binDir, "tmux.log")
		script := "#!/bin/sh\nprintf '%s\\n' \"$*\" >> '" + logFile + "'\n" + mockBody
		if err := os.WriteFile(filepath.Join(binDir, "tmux"), []byte(script), 0o700); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
		t.Setenv("MOCK_CLIENTS", "|5000|")
		t.Setenv("MOCK_SERVER_ERR", "0")
		return logFile
	}

	t.Run("ignores_stale_pane_and_reads_origin_session", func(t *testing.T) {
		logFile := setup(t)
		t.Setenv("TMUX", "/tmp/fake,123,0")
		t.Setenv("TMUX_PANE", "%999")
		if err := Refresh("$0"); err != nil {
			t.Fatalf("Refresh($0): %v", err)
		}
		h, err := Latest()
		if err != nil || h.Prefix != "C-a" || h.Prefix2 != "M-a" {
			t.Fatalf("Latest() = (%+v, %v), want C-a/M-a", h, err)
		}
		raw, _ := os.ReadFile(logFile)
		if strings.Contains(string(raw), "%999") || strings.Contains(string(raw), "display-message") {
			t.Fatalf("Refresh touched stale pane or display-message:\n%s", raw)
		}
	})

	t.Run("retires_deleted_origin_session_without_touching_others", func(t *testing.T) {
		logFile := setup(t)
		t.Setenv("TMUX", "/tmp/fake,123,1")
		if err := Refresh("$1"); err != nil {
			t.Fatalf("Refresh($1) for deleted session: %v", err)
		}
		if _, err := Latest(); err == nil {
			t.Fatal("stale refresh wrote history from an unrelated session")
		}
		raw, _ := os.ReadFile(logFile)
		if strings.Contains(string(raw), "list-keys") || strings.Contains(string(raw), "source-file") {
			t.Fatalf("stale refresh modified bindings for unrelated sessions:\n%s", raw)
		}
	})

	t.Run("propagates_real_errors", func(t *testing.T) {
		setup(t)
		t.Setenv("TMUX", "/tmp/fake,123,0")
		t.Setenv("MOCK_SERVER_ERR", "1")
		if err := Refresh("$0"); err == nil || !strings.Contains(err.Error(), "no server running") {
			t.Fatalf("Refresh($0) error = %v, want server error", err)
		}
		t.Setenv("MOCK_SERVER_ERR", "0")
		if err := os.WriteFile(os.Getenv("AX_CONFIG"), []byte("mux_binding_history = [broken\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := Refresh("$0"); err == nil {
			t.Fatal("Refresh($0) swallowed corrupt config error")
		}
	})

	t.Run("isolated_outside_tmux_and_without_enrolled_clients", func(t *testing.T) {
		logFile := setup(t)
		t.Setenv("TMUX", "")
		if err := Refresh("$0"); err != nil {
			t.Fatalf("Refresh outside tmux: %v", err)
		}
		if _, err := os.Stat(logFile); !os.IsNotExist(err) {
			t.Fatal("Refresh invoked tmux outside tmux session")
		}
		t.Setenv("TMUX", "/tmp/fake,123,0")
		t.Setenv("MOCK_CLIENTS", "")
		if err := Refresh("$0"); err != nil {
			t.Fatalf("Refresh with no enrolled clients: %v", err)
		}
		raw, _ := os.ReadFile(logFile)
		if strings.Contains(string(raw), "list-sessions") || strings.Contains(string(raw), "source-file") {
			t.Fatalf("Refresh ran work with no enrolled clients:\n%s", raw)
		}
	})
}

func TestTmuxBackgroundRefreshStaleTriggerIsolated(t *testing.T) {
	if os.Getenv("AX_TEST_TMUX") != "1" {
		t.Skip("AX_TEST_TMUX=1 enables the isolated tmux server")
	}
	axBin := os.Getenv("AX_TEST_BINARY")
	if !filepath.IsAbs(axBin) {
		t.Skip("requires absolute AX_TEST_BINARY")
	}
	tmuxBin, err := exec.LookPath("tmux")
	if err != nil {
		t.Fatal(err)
	}
	root, err := os.MkdirTemp("/tmp", "ax-muxkeys-hook-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(root) })

	clearOuterMuxEnv(t)
	cfgPath := filepath.Join(root, "ax.toml")
	t.Setenv("HOME", root)
	t.Setenv("XDG_STATE_HOME", root)
	t.Setenv("XDG_CONFIG_HOME", root)
	t.Setenv("AX_CONFIG", cfgPath)
	if err := os.WriteFile(cfgPath, []byte("mux_binding_history = true\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	sock := filepath.Join(root, "private")
	binDir := filepath.Join(root, "bin")
	if err := os.Mkdir(binDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(tmuxBin, filepath.Join(binDir, "tmux")); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+"/usr/bin:/bin")

	baseEnv := []string{
		"HOME=" + root, "XDG_STATE_HOME=" + root, "XDG_CONFIG_HOME=" + root,
		"AX_CONFIG=" + cfgPath, "PATH=" + binDir + ":/usr/bin:/bin",
		"TERM=xterm-256color", "TMUX_TMPDIR=" + root, "TMPDIR=" + root,
	}
	tmCmd := func(args ...string) *exec.Cmd {
		c := exec.Command(tmuxBin, append([]string{"-S", sock, "-f", "/dev/null"}, args...)...)
		c.Dir = root
		c.Env = baseEnv
		return c
	}
	tm := func(args ...string) string {
		t.Helper()
		out, err := tmCmd(args...).CombinedOutput()
		if err != nil {
			t.Fatalf("tmux %v: %v: %s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	t.Cleanup(func() { _ = tmCmd("kill-server").Run() })

	tm("new-session", "-ds", "enrolled", "-x", "120", "-y", "30", "/bin/sh")
	tm("set-option", "-g", "prefix", "C-g")
	tm("set-option", "-t", "enrolled", "prefix", "C-a")
	tm("set-option", "-t", "enrolled", "prefix2", "M-a")
	tm("new-session", "-ds", "other", "-x", "120", "-y", "30", "sleep 60")
	tm("set-option", "-t", "other", "prefix", "C-x")

	attachCmd := tmCmd("attach", "-t", "enrolled")
	terminal, err := pty.StartWithSize(attachCmd, &pty.Winsize{Cols: 120, Rows: 30})
	if err != nil {
		t.Fatal(err)
	}
	go func() { _, _ = io.Copy(io.Discard, terminal) }()
	t.Cleanup(func() { terminal.Close(); _ = attachCmd.Process.Kill(); _ = attachCmd.Wait() })

	wait := func(label string, ready func() bool) {
		t.Helper()
		for deadline := time.Now().Add(5 * time.Second); !ready(); {
			if time.Now().After(deadline) {
				t.Fatalf("timeout waiting for %s; panes=%q", label,
					tm("list-panes", "-a", "-F", "#{session_name}:#{window_id}.#{pane_id} mode=#{pane_in_mode} #{pane_mode}"))
			}
			time.Sleep(25 * time.Millisecond)
		}
	}

	wait("enrolled client attached", func() bool {
		return tm("list-clients", "-t", "enrolled", "-F", "#{client_pid}") != ""
	})
	serverPID := tm("display-message", "-p", "#{pid}")
	enrolledSess := tm("display-message", "-p", "-t", "enrolled", "#{session_id}")
	enrolledPane := tm("list-panes", "-t", "enrolled", "-F", "#{pane_id}")
	enrolledWin := tm("list-windows", "-t", "enrolled", "-F", "#{window_id}")
	enrolledTMUX := fmt.Sprintf("%s,%s,%s", sock, serverPID, strings.TrimPrefix(enrolledSess, "$"))

	t.Setenv("TMUX", enrolledTMUX)
	t.Setenv("TMUX_PANE", enrolledPane)
	if err := Sync(true); err != nil {
		t.Fatalf("Sync(true): %v", err)
	}
	clientPID := tm("list-clients", "-t", "enrolled", "-F", "#{client_pid}")
	hooks, err := hookEdits(axBin, true)
	if err != nil {
		t.Fatalf("hookEdits: %v", err)
	}
	if hooks != "" {
		script := "set-option -g @ax_binding_editing 1\n" + hooks + "set-option -gu @ax_binding_editing\n"
		if _, err := tmuxRun(script, "source-file", "-"); err != nil {
			t.Fatalf("install production hook: %v", err)
		}
	}
	assertPaneIntact := func(marker string) {
		t.Helper()
		if mode := tm("display-message", "-p", "-t", enrolledPane, "#{pane_in_mode} #{pane_mode}"); mode != "0" {
			t.Fatalf("pane disrupted into mode %q", mode)
		}
		if _, err := terminal.WriteString("echo " + marker + "\r"); err != nil {
			t.Fatal(err)
		}
		wait("shell executed "+marker, func() bool {
			return strings.Count(tm("capture-pane", "-pt", enrolledPane), marker) >= 2
		})
	}

	// 1. Trigger window deleted before 0.2s delayed hook fires (with stale TMUX_PANE in server env).
	t.Run("deleted_trigger_window_and_stale_pane_env", func(t *testing.T) {
		trigWin := tm("new-window", "-t", "enrolled:", "-P", "-F", "#{window_id}", "sleep 30")
		trigPane := tm("list-panes", "-t", "enrolled:"+trigWin, "-F", "#{pane_id}")
		tm("set-environment", "-g", "TMUX_PANE", trigPane)
		t.Cleanup(func() { _ = tmCmd("set-environment", "-gu", "TMUX_PANE").Run() })

		tm("bind-key", "-T", "prefix", "y", "display-message", "trig")
		tm("kill-window", "-t", "enrolled:"+trigWin)
		tm("select-window", "-t", "enrolled:"+enrolledWin)
		tm("select-pane", "-t", enrolledPane)

		wait("delayed hook wrapped prefix y", func() bool {
			return tm("show-options", "-gqv", "@ax_binding_pending") == "" &&
				strings.Contains(tm("list-keys", "-T", "prefix", "y"), dispatchMarker)
		})
		assertPaneIntact("TRIGGER_WINDOW_DELETED_INTACT")
		h, err := Latest()
		if err != nil || h.Prefix != "C-a" || h.Prefix2 != "M-a" {
			t.Fatalf("Latest() = (%+v, %v), want C-a/M-a", h, err)
		}
	})

	// 2. Originating session deleted before 0.2s delayed hook fires: retire without touching enrolled session.
	t.Run("deleted_origin_session_retires_cleanly", func(t *testing.T) {
		before, err := Latest()
		if err != nil {
			t.Fatalf("Latest() before: %v", err)
		}
		tm("new-session", "-ds", "ephemeral", "-x", "80", "-y", "24", "sleep 30")
		tm("set-option", "-t", "ephemeral", "prefix", "C-z")
		// Trigger the real after-bind-key hook targeting ephemeral via an attached client on ephemeral,
		// then immediately kill ephemeral before the 0.2s delay fires.
		ephCmd := tmCmd("attach", "-t", "ephemeral")
		ephPTY, err := pty.StartWithSize(ephCmd, &pty.Winsize{Cols: 80, Rows: 24})
		if err != nil {
			t.Fatal(err)
		}
		go func() { _, _ = io.Copy(io.Discard, ephPTY) }()
		t.Cleanup(func() { ephPTY.Close(); _ = ephCmd.Process.Kill(); _ = ephCmd.Wait() })
		wait("ephemeral attached", func() bool {
			return tm("list-clients", "-t", "ephemeral", "-F", "#{client_pid}") != ""
		})

		tm("bind-key", "-T", "prefix", "Y", "display-message", "eph")
		tm("kill-session", "-t", "ephemeral")
		wait("stale hook retired", func() bool {
			return tm("show-options", "-gqv", "@ax_binding_pending") == ""
		})
		assertPaneIntact("ORIGIN_SESSION_DELETED_INTACT")
		if strings.Contains(tm("list-keys", "-T", "prefix", "Y"), dispatchMarker) {
			t.Fatal("stale refresh for deleted session modified bindings")
		}
		after, err := Latest()
		if err != nil || after.ID != before.ID || after.Prefix != "C-a" || after.Prefix2 != "M-a" {
			t.Fatalf("stale refresh altered history: before=%+v after=%+v err=%v", before, after, err)
		}
		if got := tm("show-options", "-gqv", clientOption); got != "|"+clientPID+"|" {
			t.Fatalf("%s = %q, want |%s|", clientOption, got, clientPID)
		}
	})

	// 3. Real hook error (corrupt AX_CONFIG) must log diagnostics without injecting tmux copy-mode/view-mode.
	t.Run("real_hook_error_logged_without_copy_mode", func(t *testing.T) {
		if err := os.WriteFile(cfgPath, []byte("mux_binding_history = [broken\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.WriteFile(cfgPath, []byte("mux_binding_history = true\n"), 0o600) })

		tm("bind-key", "-T", "prefix", "Q", "display-message", "errtest")
		wait("failing hook cleared pending and wrote ax log", func() bool {
			if tm("show-options", "-gqv", "@ax_binding_pending") != "" {
				return false
			}
			data, err := os.ReadFile(filepath.Join(root, "ax", "log"))
			return err == nil && strings.Contains(string(data), "ax binding refresh:")
		})
		assertPaneIntact("REAL_HOOK_ERROR_NO_COPY_MODE")
	})
}
