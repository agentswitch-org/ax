package mux

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/live"
)

func TestHelperDaemonCommandsExcludedAcrossBackendsAndClassifier(t *testing.T) {
	cfg := config.Config{
		Harnesses: append(config.Default().Harnesses,
			config.Harness{Name: "cx", Format: "codex", Launch: "cx", Resume: "cx resume {id}"},
			config.Harness{Name: "oc", Format: "opencode", Launch: "oc", Resume: "oc -s {id}"},
			config.Harness{Name: "jsoc", Format: "opencode", Launch: "node /opt/opencode.js", Resume: "node /opt/opencode.js -s {id}"},
			config.Harness{Name: "jspi", Format: "pi", Launch: "bun run /opt/pi.ts", Resume: "bun run /opt/pi.ts --session {session}"},
		),
	}
	names := cfg.HarnessNames()

	t.Run("pane-harness-and-matchers-exclude-helpers-preserve-interactive", func(t *testing.T) {
		nonInteractive := []struct {
			name  string
			cmd   string
			start string
		}{
			{"opencode-serve", "opencode", "opencode serve"},
			{"opencode-serve-port", "opencode", "opencode serve --port 4096"},
			{"opencode-web", "opencode", "opencode web --port 3000"},
			{"opencode-acp", "opencode", "opencode acp"},
			{"opencode-mcp", "opencode", "opencode mcp list"},
			{"opencode-run", "opencode", "opencode run 'summarize diff'"},
			{"codex-app-server", "codex", "codex app-server --listen unix:///tmp/codex.sock"},
			{"codex-config-app-server", "codex", "codex -c foo=bar app-server"},
			{"codex-mcp-server", "codex", "codex mcp-server"},
			{"codex-exec-server", "codex", "codex exec-server"},
			{"codex-mcp", "codex", "codex mcp list"},
			{"codex-exec", "codex", "codex exec 'review diff'"},
			{"codex-alias-app-server", "cx", "cx app-server"},
			{"opencode-alias-serve", "oc", "oc serve --port 4096"},
			{"claude-mcp", "claude", "claude mcp serve"},
			{"claude-print", "claude", "claude --print 'hello'"},
			{"claude-short-p", "claude", "claude -p 'hello'"},
			{"omp-serve", "omp", "omp serve"},
			{"omp-rpc", "omp", "omp --mode=rpc"},
			{"omp-lease", "omp", "omp session lease --json"},
			{"omp-auth", "omp", "omp --session-id id auth"},
			{"omp-restored-utility", "omp", "omp --restore saved.jsonl session lease --json"},
			{"omp-prompt-print", "omp", "omp --resume saved.jsonl serve --print"},
			{"pi-list", "pi", "pi --session-id id list"},
			{"pi-mode-rpc", "pi", "pi --mode rpc"},
			{"pi-short-p", "pi", "pi -p 'question'"},
			{"agy-prompt", "agy", "agy --prompt 'one shot'"},
			{"grok-prompt", "grok", "grok --prompt=query"},
			{"env-wrapped-codex-app-server", "codex", "env FOO=1 codex app-server"},
			{"interpreter-opencode-serve", "node", "node /opt/opencode.js serve --port 4096"},
			{"interpreter-pi-rpc", "bun", "bun run /opt/pi.ts --mode rpc"},
		}
		for _, tc := range nonInteractive {
			t.Run("exclude-"+tc.name, func(t *testing.T) {
				p := Pane{ID: "%1", Locator: "w:1.0", Cmd: tc.cmd, Start: tc.start, Tag: "stale-tag"}
				if got := p.harnessForConfig(names, cfg.Harnesses); got != "" {
					t.Fatalf("%s (%q): harnessForConfig = %q, want empty", tc.name, tc.start, got)
				}
				if isOpenCodePaneForConfig(p, names, cfg.Harnesses) {
					t.Fatalf("%s: matched isOpenCodePaneForConfig", tc.name)
				}
				if isCodexPaneForConfig(p, names, cfg.Harnesses) {
					t.Fatalf("%s: matched isCodexPaneForConfig", tc.name)
				}
				if IsOMPPane(p) {
					t.Fatalf("%s: matched IsOMPPane", tc.name)
				}
				if paneCmdMayOwnTagForConfig(p, names, cfg.Harnesses) {
					t.Fatalf("%s: helper/daemon must not own tag", tc.name)
				}
				if _, ok := SessionPane([]Pane{p}, "stale-tag"); ok {
					t.Fatalf("%s: helper/daemon must not match SessionPane by stale Tag", tc.name)
				}
			})
		}

		interactive := []struct {
			name  string
			cmd   string
			start string
			want  string
		}{
			{"opencode-bare", "opencode", "opencode", "opencode"},
			{"opencode-dir", "opencode", "opencode .", "opencode"},
			{"opencode-session", "opencode", "opencode -s ses_abc123", "opencode"},
			{"opencode-attach", "opencode", "opencode attach http://127.0.0.1:4096", "opencode"},
			{"opencode-model-serve", "opencode", "opencode -m serve", "opencode"},
			{"codex-bare", "codex", "codex", "codex"},
			{"codex-resume", "codex", "codex resume 019a0000-0000-7000-8000-000000000001", "codex"},
			{"codex-fork", "codex", "codex fork 019a0000-0000-7000-8000-000000000001", "codex"},
			{"codex-profile-model-exec", "codex", "codex -p work -m exec 'fix app-server'", "codex"},
			{"codex-double-dash", "codex", "codex -- app-server", "codex"},
			{"codex-prompt-review", "codex", "codex 'review this PR'", "codex"},
			{"codex-from-login-shell", "codex", "zsh", "codex"},
			{"claude-resume", "claude", "claude --resume 1234", "claude"},
			{"claude-model-mcp", "claude", "claude --model mcp", "claude"},
			{"claude-double-dash", "claude", "claude -- --print", "claude"},
			{"pi-session", "pi", "pi --session /tmp/s.jsonl", "pi"},
			{"omp-bare", "omp", "omp", "omp"},
			{"omp-prompt", "omp", "omp --session-id id --model small serve", "omp"},
			{"omp-resumed-prompt", "omp", "omp --resume saved.jsonl list", "omp"},
			{"omp-restored-prompt", "omp", "omp --restore saved.jsonl rpc", "omp"},
			{"agy-interactive", "agy", "agy --prompt-interactive 'hello'", "agy"},
			{"interpreter-opencode-interactive", "node", "node /opt/opencode.js -s ses_abc", "jsoc"},
		}
		for _, tc := range interactive {
			t.Run("preserve-"+tc.name, func(t *testing.T) {
				p := Pane{ID: "%1", Locator: "w:1.0", Cmd: tc.cmd, Start: tc.start}
				if got := p.harnessForConfig(names, cfg.Harnesses); got != tc.want {
					t.Fatalf("%s (%q): harnessForConfig = %q, want %q", tc.name, tc.start, got, tc.want)
				}
			})
		}
	})

	t.Run("tmux-foreground-excludes-helpers-and-keeps-sibling-interactive-owner", func(t *testing.T) {
		oldArgv := processArgvFn
		t.Cleanup(func() { processArgvFn = oldArgv })
		argvByPID := map[int][]string{
			101: {"opencode", "serve", "--port", "4096"},
			102: {"codex", "app-server", "--listen", "unix:///tmp/c.sock"},
			103: {"codex", "resume", "019a0000-0000-7000-8000-000000000001"},
			104: {"codex", "mcp-server"},
			105: {"node", "/opt/opencode.js", "serve"},
			106: {"omp", "serve"},
			107: {"agy", "--prompt", "one shot"},
		}
		processArgvFn = func(pid int) []string { return argvByPID[pid] }

		pAgy := Pane{ID: "%7", Cmd: "agy", Start: "zsh", Locator: "w:1.6"}
		applyTmuxForegroundListingForConfig(&pAgy, "107 107 107 agy --prompt one shot\n", names, cfg.Harnesses, "")
		if IsAntigravityPane(pAgy) || pAgy.Harness(names) != "" {
			t.Fatalf("rejected agy helper eligible for conversation identification: %+v", pAgy)
		}

		// Standalone opencode serve in tmux: rejected as interactive agent, preserves real Cmd.
		pOC := Pane{ID: "%1", Cmd: "opencode", Locator: "w:1.0"}
		applyTmuxForegroundListingDetailWithSpecForConfig(&pOC, "101 101 101 opencode serve --port 4096\n", names, cfg.Harnesses, tmuxAttachSpec{})
		if pOC.Agent != "" || !pOC.fgRejected || pOC.Cmd != "opencode" || pOC.Harness(names) != "" {
			t.Fatalf("tmux opencode serve misclassified: %+v", pOC)
		}

		// Standalone codex app-server in tmux: rejected, preserves real Cmd.
		pCX := Pane{ID: "%2", Cmd: "codex", Locator: "w:1.1"}
		applyTmuxForegroundListingDetailWithSpecForConfig(&pCX, "102 102 102 codex app-server --listen unix:///tmp/c.sock\n", names, cfg.Harnesses, tmuxAttachSpec{})
		if pCX.Agent != "" || !pCX.fgRejected || pCX.Cmd != "codex" || pCX.Harness(names) != "" {
			t.Fatalf("tmux codex app-server misclassified: %+v", pCX)
		}

		// Interpreter-wrapped opencode serve in tmux: rejected.
		pNode := Pane{ID: "%3", Cmd: "node", Locator: "w:1.2"}
		applyTmuxForegroundListingDetailWithSpecForConfig(&pNode, "105 105 105 node /opt/opencode.js serve\n", names, cfg.Harnesses, tmuxAttachSpec{})
		if pNode.Agent != "" || !pNode.fgRejected || pNode.Cmd != "node" {
			t.Fatalf("tmux interpreter opencode serve misclassified: %+v", pNode)
		}

		// Interactive codex + helper codex mcp-server in the same foreground pgrp:
		// helper is ignored so interactive codex is NOT falsely marked ambiguous!
		pReal := Pane{ID: "%4", Cmd: "codex", Locator: "w:1.3"}
		listing := "103 103 103 codex resume 019a0000-0000-7000-8000-000000000001\n104 103 103 codex mcp-server\n"
		ambig, _, _ := applyTmuxForegroundListingDetailWithSpecForConfig(&pReal, listing, names, cfg.Harnesses, tmuxAttachSpec{})
		if ambig || pReal.fgRejected || pReal.Agent != "codex" || pReal.PID != 103 || pReal.SessionID != "019a0000-0000-7000-8000-000000000001" {
			t.Fatalf("interactive codex with sibling mcp-server helper failed: ambig=%v pane=%+v", ambig, pReal)
		}

		// Flattened ps output (processArgvFn returns nil): opencode serve and codex app-server still excluded,
		// while interactive prompt `codex review this PR` is NOT falsely excluded.
		processArgvFn = func(int) []string { return nil }
		pFlatOC := Pane{ID: "%5", Cmd: "opencode", Locator: "w:1.4"}
		applyTmuxForegroundListingDetailWithSpecForConfig(&pFlatOC, "201 201 201 opencode serve --port 4096\n", names, cfg.Harnesses, tmuxAttachSpec{})
		if pFlatOC.Agent != "" || !pFlatOC.fgRejected {
			t.Fatalf("flattened ps opencode serve misclassified: %+v", pFlatOC)
		}
		pFlatPrompt := Pane{ID: "%6", Cmd: "codex", Locator: "w:1.5"}
		applyTmuxForegroundListingDetailWithSpecForConfig(&pFlatPrompt, "202 202 202 codex review this PR\n", names, cfg.Harnesses, tmuxAttachSpec{})
		if pFlatPrompt.fgRejected || pFlatPrompt.Agent != "codex" || pFlatPrompt.PID != 202 {
			t.Fatalf("flattened ps interactive codex prompt was falsely excluded: %+v", pFlatPrompt)
		}
	})

	t.Run("tern-foreground-excludes-helpers-and-preserves-real-foreground", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("Tern stub is POSIX shell")
		}
		root := t.TempDir()
		t.Setenv("XDG_STATE_HOME", root)
		t.Setenv("XDG_CONFIG_HOME", root)
		for _, k := range []string{"TMUX", "ZELLIJ", "HERDR_SOCKET", "HC_TERMINAL_ID"} {
			t.Setenv(k, "")
		}
		pid := os.Getpid()
		ternBin := filepath.Join(root, "fake-tern")
		script := fmt.Sprintf("#!/bin/sh\nif [ \"$1\" = process ]; then printf '{\"pane\":3,\"group\":%d}\\n'; exit 0; fi\nexit 1\n", pid)
		if err := os.WriteFile(ternBin, []byte(script), 0o700); err != nil {
			t.Fatal(err)
		}
		t.Setenv("TERM_PROGRAM", "tern")
		t.Setenv("TERN_PANE", "3")
		t.Setenv("TERN_WINDOW_KEY", "")
		t.Setenv("TERN_PANE_SOCKET", filepath.Join(root, "daemon.sock"))
		t.Setenv("TERN_EXE", ternBin)

		oldArgv := processArgvFn
		t.Cleanup(func() { processArgvFn = oldArgv })
		run := func(argv []string) Pane {
			processArgvFn = func(got int) []string {
				if got == pid {
					return argv
				}
				return nil
			}
			p := Pane{ID: "tern:fixture-3", Location: Location{Instance: "tern:fixture", SessionID: "1", WindowID: "2"}}
			currentTern().foreground(context.Background(), "3", &p, cfg, names, nil)
			return p
		}

		for _, tc := range []struct {
			name    string
			argv    []string
			wantCmd string
		}{
			{"opencode-serve", []string{"/usr/local/bin/opencode", "serve", "--port", "4096"}, "opencode"},
			{"codex-app-server", []string{"/usr/local/bin/codex", "app-server", "--listen", "unix:///tmp/s"}, "codex"},
			{"omp-serve", []string{"omp", "serve"}, "omp"},
			{"node-opencode-serve", []string{"node", "/opt/opencode.js", "serve"}, "node"},
		} {
			p := run(tc.argv)
			if !p.fgRejected || p.Agent != "" || p.Harness(names) != "" || IsOpenCodePane(p, names, nil) || IsCodexPane(p, names) || IsOMPPane(p) {
				t.Fatalf("Tern %s attributed as interactive agent: %+v", tc.name, p)
			}
			if p.PID != pid || p.Cmd != tc.wantCmd || p.Start == "" {
				t.Fatalf("Tern %s lost real foreground metadata: %+v", tc.name, p)
			}
		}

		// Real interactive Tern foreground is preserved.
		pInteractive := run([]string{"/usr/local/bin/opencode", "--session", "ses_real"})
		if pInteractive.fgRejected || pInteractive.Harness(names) != "opencode" || pInteractive.PID != pid {
			t.Fatalf("Tern interactive opencode regressed: %+v", pInteractive)
		}
		pInteractiveCodex := run([]string{"/usr/local/bin/codex", "resume", "019a0000-0000-7000-8000-000000000001"})
		if pInteractiveCodex.fgRejected || pInteractiveCodex.Harness(names) != "codex" || pInteractiveCodex.PID != pid {
			t.Fatalf("Tern interactive codex regressed: %+v", pInteractiveCodex)
		}
	})

	t.Run("rex-herdr-and-desktop-exclude-helpers-preserve-real-foreground", func(t *testing.T) {
		// Rex
		pRex := Pane{ID: "b1", PID: 301, Cmd: "opencode"}
		rexIdentify(&pRex, rexProcess{PID: 301, Name: "opencode"}, []string{"opencode", "serve"}, cfg, names, "", live.Entry{})
		if !pRex.fgRejected || pRex.Agent != "" || pRex.Harness(names) != "" || pRex.Cmd != "opencode" {
			t.Fatalf("Rex opencode serve misclassified: %+v", pRex)
		}
		pRexReal := Pane{ID: "b2", PID: 302, Cmd: "codex"}
		rexIdentify(&pRexReal, rexProcess{PID: 302, Name: "codex"}, []string{"codex", "resume", "019a0000-0000-7000-8000-000000000001"}, cfg, names, "", live.Entry{})
		if pRexReal.fgRejected || pRexReal.Agent != "codex" || pRexReal.SessionID != "019a0000-0000-7000-8000-000000000001" {
			t.Fatalf("Rex interactive codex regressed: %+v", pRexReal)
		}

		// Herdr TUI
		var hInfo herdrProcessInfo
		hInfo.Processes = append(hInfo.Processes, struct {
			PID                int
			Name, Cmdline, Cwd string
			Argv               []string
		}{PID: 401, Name: "codex", Argv: []string{"codex", "app-server"}})
		hp := herdrInventoryPaneOpts(
			herdrPane{ID: "h1", Agent: "codex", Tokens: map[string]string{"ax_session": "stale-1"}},
			hInfo,
			names, nil, nil, false,
		)
		if !hp.fgRejected || hp.Agent != "" || hp.SessionID != "" || hp.Harness(names) != "" || hp.Cmd != "codex" || hp.PID != 401 {
			t.Fatalf("Herdr codex app-server misclassified: %+v", hp)
		}

		// Herdr Desktop
		dt := desktopTerminal{
			Address: "t1",
			State:   "live",
			Labels:  map[string]string{desktopAgent: "stale-2"},
			Foreground: &struct {
				PID       int
				Name, Cwd string
				Argv      []string
			}{PID: 501, Name: "opencode", Argv: []string{"opencode", "serve", "--port", "4096"}},
		}
		dp := dt.paneWithConfigAndHosts(Location{Instance: "core", SessionID: "s1", WindowID: "tab1"}, names, cfg.Harnesses, nil)
		if !dp.fgRejected || dp.SessionID != "" || dp.Harness(names) != "" || dp.Cmd != "opencode" || dp.PID != 501 {
			t.Fatalf("Herdr Desktop opencode serve misclassified: %+v", dp)
		}
	})
}

func TestEnvDiscoveryFailClosedAndMatcherBoundaries(t *testing.T) {
	t.Run("discovery-rejects-unsupported-env-flags-and-missing-operands", func(t *testing.T) {
		badTransports := []string{
			"env -0 ssh box",
			"env --null ssh box",
			"genv -P /usr/bin ssh box",
			"env --help ssh box",
			"env -Z ssh box",
			"env -u",
			"env -C",
			"env -a",
			"env -P",
			"env FOO=1",
		}
		for _, tr := range badTransports {
			h := config.Host{Name: "box", Transport: tr}
			if fields, ep, ok := ResolveHostTransport(h, "/tmp"); ok || len(fields) != 0 || ep != "" {
				t.Fatalf("ResolveHostTransport(%q) = (%v, %q, %v), want fail closed", tr, fields, ep, ok)
			}
			fields, _, err := h.TransportFields(true)
			if err != nil {
				t.Fatalf("TransportFields(%q): %v", tr, err)
			}
			if unwrapped := UnwrapEnvFields(fields); len(unwrapped) == 0 || unwrapped[0] != fields[0] {
				t.Fatalf("UnwrapEnvFields(%q) = %v, want fail-closed un-unwrapped %v", tr, unwrapped, fields)
			}
			if _, ok := ResolveTransportFields(fields); ok {
				t.Fatalf("ResolveTransportFields(%q) must fail closed", tr)
			}
			p := Pane{ID: "%1", Cmd: "ssh", Tag: "box/s1", PID: 99, Cwd: "/tmp"}
			spec, _, envUnv := prepareTmuxForegroundWithSpecForConfig(&p, map[string]bool{}, nil, []config.Host{h})
			if !spec.splitFailed || !envUnv {
				t.Fatalf("prepareTmuxForeground(%q): want splitFailed=true, envUnverified=true; got spec=%+v envUnv=%v", tr, spec, envUnv)
			}
			if matched, unv := herdrPaneMatchesRemoteTransportStatus(p, "box/s1", "box/s1", []config.Host{h}); matched || !unv {
				t.Fatalf("herdrPaneMatchesRemoteTransportStatus(%q) = (%v, %v), want (false, true)", tr, matched, unv)
			}
			if matched, unv, _ := zellijPaneMatchesRemoteTransportStatus(p, "ssh box", "ssh box", "box/s1", []config.Host{h}); matched || !unv {
				t.Fatalf("zellijPaneMatchesRemoteTransportStatus(%q) = (%v, %v), want (false, true)", tr, matched, unv)
			}
		}
	})

	t.Run("format-vs-specific-matcher-exclusions-stay-distinct", func(t *testing.T) {
		harnesses := []config.Harness{
			{Name: "codex", Format: "codex", Launch: "env FOO=1 codex"},
			{Name: "custom-adapter", Format: "adapter:ext", Launch: "env FOO=1 custom-adapter"},
			{Name: "claude", Format: "claude", Launch: "claude"},
			{Name: "other-ext", Format: "adapter:other", Launch: "other-ext"},
		}
		fmtMatcher := buildFormatHarnessMatcher(harnesses, "codex")
		// Format matcher pre-seeds other builtins (e.g. pi) AND exempts adapter:* harnesses.
		if !fmtMatcher.otherNonAdapterNames["pi"] || !fmtMatcher.otherNonAdapterNames["claude"] {
			t.Fatalf("format matcher missing builtin exclusions: %+v", fmtMatcher.otherNonAdapterNames)
		}
		if fmtMatcher.otherNonAdapterNames["custom-adapter"] {
			t.Fatalf("format matcher must exempt adapter:* harnesses: %+v", fmtMatcher.otherNonAdapterNames)
		}
		// Specific matcher excludes other configured harnesses (including adapter:*) without pre-seeding builtins.
		specMatcher := buildSpecificHarnessMatcher("custom-adapter", harnesses)
		if !specMatcher.otherNonAdapterNames["other-ext"] || !specMatcher.otherNonAdapterNames["codex"] {
			t.Fatalf("specific matcher missing configured exclusions: %+v", specMatcher.otherNonAdapterNames)
		}
		if specMatcher.otherNonAdapterNames["pi"] {
			t.Fatalf("specific matcher must not pre-seed unconfigured builtins: %+v", specMatcher.otherNonAdapterNames)
		}
		// Both unwrap env-wrapped commands cleanly.
		if !fmtMatcher.execs["codex"] || !specMatcher.execs["custom-adapter"] {
			t.Fatalf("expected env-wrapped executables in matchers: fmt=%v spec=%v", fmtMatcher.execs, specMatcher.execs)
		}
	})
}

type fallbackCheckMux struct {
	Multiplexer
	inv    Inventory
	sent   int
	intCnt int
	closed int
}

func (m *fallbackCheckMux) Active() bool                    { return true }
func (m *fallbackCheckMux) HasWindows() bool                { return true }
func (m *fallbackCheckMux) Inventory() (Inventory, error)   { return m.inv, nil }
func (m *fallbackCheckMux) Send(string, string, bool) error { m.sent++; return nil }
func (m *fallbackCheckMux) Interrupt(string) error          { m.intCnt++; return nil }
func (m *fallbackCheckMux) CloseWindow(string) error        { m.closed++; return nil }

func TestFallbackTargetVerificationAcrossSendInterruptAndClose(t *testing.T) {
	loc := Location{Instance: "1:1", SessionID: "$1", WindowID: "@1"}
	m := &fallbackCheckMux{inv: Inventory{
		Panes: []Pane{{ID: "%1", Locator: "w:1.0", Location: loc, Cmd: "claude", Agent: "claude", SessionID: "other-sess"}},
	}}
	if err := SendCheckedOrVerified(m, "%1", "want-sess", "hi", true, nil); err == nil || m.sent != 0 {
		t.Fatalf("SendCheckedOrVerified must block switched session: err=%v sent=%d", err, m.sent)
	}
	if err := InterruptCheckedOrVerified(m, "%1", "want-sess", nil); err == nil || m.intCnt != 0 {
		t.Fatalf("InterruptCheckedOrVerified must block switched session: err=%v int=%d", err, m.intCnt)
	}
	if err := CloseChecked(m, "%1", "want-sess", nil); err == nil || m.closed != 0 {
		t.Fatalf("CloseChecked must block switched session: err=%v closed=%d", err, m.closed)
	}
	// Custom verifier error propagates and blocks close/send/interrupt.
	veto := errors.New("owner switched")
	if err := CloseChecked(m, "%1", "", func(Pane) error { return veto }); !errors.Is(err, veto) || m.closed != 0 {
		t.Fatalf("CloseChecked must enforce verify callback: err=%v closed=%d", err, m.closed)
	}
	// Non-Inspector mux reports exact action label in error.
	nonInsp := none{}
	for _, tc := range []struct {
		name string
		err  error
		want string
	}{
		{"send", SendCheckedOrVerified(nonInsp, "%1", "want-sess", "hi", true, nil), "input delivery"},
		{"interrupt", InterruptCheckedOrVerified(nonInsp, "%1", "want-sess", nil), "interrupt"},
		{"close", CloseChecked(nonInsp, "%1", "want-sess", nil), "close"},
	} {
		if tc.err == nil || !strings.Contains(tc.err.Error(), tc.want) {
			t.Fatalf("%s non-inspector error = %v, want substring %q", tc.name, tc.err, tc.want)
		}
	}
}

func TestRememberSingleLocationsPreservesPriorDeadInstanceWhileClearingCurrentDisappeared(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	scope := "tmux:/tmp/crash-safe-remember.sock"
	deadLoc := Location{Instance: "100:1", SessionID: "$1", Session: "work", WindowID: "@1", Window: "old"}
	liveLoc1 := Location{Instance: "200:2", SessionID: "$1", Session: "work", WindowID: "@1", Window: "keep"}
	liveLoc2 := Location{Instance: "200:2", SessionID: "$1", Session: "work", WindowID: "@2", Window: "closed"}
	now := time.Now().UTC()

	// Seed prior dead instance (100:1) and current instance (200:2) with active panes.
	inv1 := Inventory{
		Scope:    scope,
		Complete: true,
		Windows: map[string]LocationRecord{
			deadLoc.Key(): {
				Location: deadLoc, WindowIndex: 1, LastSeen: now.Add(-time.Hour),
				Agents: []string{"prior-sess"}, Latest: []string{"prior-sess"},
				Panes: []PaneRecord{{PaneIndex: 0, PaneID: "%1", SessionID: "prior-sess", Harness: "claude", Cwd: "/repo"}},
			},
		},
	}
	if _, err := RememberLocations(inv1); err != nil {
		t.Fatal(err)
	}
	inv2 := Inventory{
		Scope:    scope,
		Complete: true,
		Windows: map[string]LocationRecord{
			liveLoc1.Key(): {
				Location: liveLoc1, WindowIndex: 1, LastSeen: now,
				Agents: []string{"keep-sess"}, Latest: []string{"keep-sess"},
				Panes: []PaneRecord{{PaneIndex: 0, PaneID: "%10", SessionID: "keep-sess", Harness: "claude", Cwd: "/repo"}},
			},
			liveLoc2.Key(): {
				Location: liveLoc2, WindowIndex: 2, LastSeen: now,
				Agents: []string{"closed-sess"}, Latest: []string{"closed-sess"},
				Panes: []PaneRecord{{PaneIndex: 0, PaneID: "%11", SessionID: "closed-sess", Harness: "codex", Cwd: "/repo"}},
			},
		},
	}
	if _, err := RememberLocations(inv2); err != nil {
		t.Fatal(err)
	}

	// Next authoritative snapshot on 200:2: liveLoc2 disappeared, liveLoc1 still alive.
	inv3 := Inventory{
		Scope:    scope,
		Complete: true,
		Windows: map[string]LocationRecord{
			liveLoc1.Key(): {
				Location: liveLoc1, WindowIndex: 1, LastSeen: now.Add(time.Minute),
				Agents: []string{"keep-sess"}, Latest: []string{"keep-sess"},
				Panes: []PaneRecord{{PaneIndex: 0, PaneID: "%10", SessionID: "keep-sess", Harness: "claude", Cwd: "/repo"}},
			},
		},
	}
	stored, err := RememberLocations(inv3)
	if err != nil {
		t.Fatal(err)
	}
	// Prior dead instance (100:1) Panes MUST remain frozen for crash-safe restore.
	if got := stored[deadLoc.Key()].Panes; len(got) != 1 || got[0].SessionID != "prior-sess" {
		t.Fatalf("prior dead instance Panes must stay frozen: got %+v", got)
	}
	// Disappeared window on SAME live instance (200:2) MUST clear active Panes (exited intentionally).
	if got := stored[liveLoc2.Key()].Panes; len(got) != 0 {
		t.Fatalf("disappeared window on same live instance must clear active Panes: got %+v", got)
	}
	// Live window on 200:2 keeps its active pane.
	if got := stored[liveLoc1.Key()].Panes; len(got) != 1 || got[0].SessionID != "keep-sess" {
		t.Fatalf("live window lost active pane: got %+v", got)
	}
}
