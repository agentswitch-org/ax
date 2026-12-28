package mux

import (
	"slices"
	"strings"
	"testing"

	"github.com/agentswitch-org/ax/internal/config"
)

func TestSSHPeerPolicyRemoteAttachIdentity(t *testing.T) {
	posixHost := config.Host{Name: "box", Transport: "ssh box", Shell: "posix"}
	envSSHHost := config.Host{Name: "envbox", Transport: "env FOO=1 ssh box", Shell: "posix"}
	pwshHost := config.Host{Name: "winbox", Transport: "ssh winbox", Shell: "pwsh"}
	rawHost := config.Host{Name: "rawbox", Transport: "ssh box", RawArgv: true}
	customHost := config.Host{Name: "bridge", Transport: "bridge box", Shell: "posix"}

	// Marked and legacy unmarked POSIX + env-wrapped SSH + pwsh attach commands match.
	for _, tc := range []struct {
		name string
		host config.Host
		rest []string
	}{
		{"posix marked", posixHost, posixHost.SSHPeerAXWords([]string{"ssh", "-t", "box"}, "attach", "rem-1", "--args", "")},
		{"posix marked yolo", posixHost, posixHost.SSHPeerAXWords([]string{"ssh", "-t", "box"}, "attach", "rem-1", "--yolo")},
		{"posix legacy", posixHost, posixHost.AXWords("attach", "rem-1", "--args", "")},
		{"env ssh marked", envSSHHost, envSSHHost.SSHPeerAXWords([]string{"env", "FOO=1", "ssh", "box"}, "attach", "rem-1")},
		{"env ssh legacy", envSSHHost, envSSHHost.AXWords("attach", "rem-1")},
		{"pwsh marked", pwshHost, pwshHost.SSHPeerAXWords([]string{"ssh", "-t", "winbox"}, "attach", "rem-1", "--args", "it's ok")},
		{"pwsh legacy", pwshHost, pwshHost.AXWords("attach", "rem-1", "--args", "it's ok")},
		{"raw legacy", rawHost, rawHost.AXWords("attach", "rem-1")},
		{"custom legacy", customHost, customHost.AXWords("attach", "rem-1")},
	} {
		run, ok := remoteAttachIdentity(tc.rest, tc.host, "rem-1")
		if !ok || run != "" {
			t.Errorf("%s: remoteAttachIdentity(%q) = (%q, %v), want (\"\", true)", tc.name, tc.rest, run, ok)
		}
		if !RemoteAttachTailMatches(tc.rest, tc.host, "rem-1") {
			t.Errorf("%s: RemoteAttachTailMatches(%q) = false, want true", tc.name, tc.rest)
		}
	}

	// Reject spoofed env vars, invalid origin values, double markers, injection,
	// markers on non-SSH/raw transports, and marked __ax_view.
	runID := strings.Repeat("a", 32)
	for _, tc := range []struct {
		name string
		host config.Host
		rest []string
	}{
		{"posix spoofed env", posixHost, []string{"env FOO=1 'ax'", "'attach'", "'rem-1'"}},
		{"posix bad origin", posixHost, []string{"env AX_ORIGIN_CLIENT=evil 'ax'", "'attach'", "'rem-1'"}},
		{"posix double marker", posixHost, []string{"env AX_ORIGIN_CLIENT=ssh:peer env AX_ORIGIN_CLIENT=ssh:peer 'ax'", "'attach'", "'rem-1'"}},
		{"posix marked view", posixHost, posixHost.PrefixSSHPeerPolicy(posixHost.AXWords("__ax_view", "rem-1", runID))},
		{"pwsh spoofed env", pwshHost, []string{"$env:FOO='ssh:peer'; & 'ax'", "'attach'", "'rem-1'"}},
		{"pwsh injected cmd", pwshHost, []string{"$env:AX_ORIGIN_CLIENT='ssh:peer'; calc; & 'ax'", "'attach'", "'rem-1'"}},
		{"pwsh newline after marker", pwshHost, []string{"$env:AX_ORIGIN_CLIENT='ssh:peer';\n& 'ax'", "'attach'", "'rem-1'"}},
		{"pwsh marked view", pwshHost, pwshHost.PrefixSSHPeerPolicy(pwshHost.AXWords("__ax_view", "rem-1", runID))},
		{"raw marked rejected", rawHost, []string{"env", "AX_ORIGIN_CLIENT=ssh:peer", "ax", "attach", "rem-1"}},
		{"custom non-ssh marked rejected", customHost, []string{"env AX_ORIGIN_CLIENT=ssh:peer 'ax'", "'attach'", "'rem-1'"}},
	} {
		if _, ok := remoteAttachIdentity(tc.rest, tc.host, "rem-1"); ok {
			t.Errorf("%s: remoteAttachIdentity(%q) unexpectedly matched", tc.name, tc.rest)
		}
	}
}

func TestSSHPeerPolicyTmuxForeground(t *testing.T) {
	posixHost := config.Host{Name: "devbox", Transport: "ssh devbox", Shell: "posix"}
	envHost := config.Host{Name: "envbox", Transport: "env FOO=1 ssh envbox", Shell: "posix"}
	pwshHost := config.Host{Name: "winbox", Transport: "ssh winbox", Shell: "pwsh"}
	customHost := config.Host{Name: "bridge", Transport: "bridge box", Shell: "posix"}

	oldArgv := processArgvFn
	t.Cleanup(func() { processArgvFn = oldArgv })

	// Exact-argv path: marked and legacy unmarked POSIX, env-ssh, and pwsh match;
	// spoofed env var and marked non-SSH fail.
	for _, tc := range []struct {
		name      string
		host      config.Host
		argv      []string
		wantMatch bool
	}{
		{
			name:      "posix marked",
			host:      posixHost,
			argv:      append([]string{"ssh", "-t", "devbox"}, posixHost.SSHPeerAXWords([]string{"ssh", "-t", "devbox"}, "attach", "rem-1", "--args", "")...),
			wantMatch: true,
		},
		{
			name:      "posix legacy",
			host:      posixHost,
			argv:      append([]string{"ssh", "-t", "devbox"}, posixHost.AXWords("attach", "rem-1", "--args", "")...),
			wantMatch: true,
		},
		{
			name:      "posix spoofed env",
			host:      posixHost,
			argv:      []string{"ssh", "-t", "devbox", "env FOO=1 'ax'", "'attach'", "'rem-1'"},
			wantMatch: false,
		},
		{
			name:      "env-wrapped ssh marked",
			host:      envHost,
			argv:      append([]string{"ssh", "envbox"}, envHost.SSHPeerAXWords([]string{"env", "FOO=1", "ssh", "envbox"}, "attach", "rem-1", "--yolo")...),
			wantMatch: true,
		},
		{
			name:      "pwsh marked",
			host:      pwshHost,
			argv:      append([]string{"ssh", "-t", "winbox"}, pwshHost.SSHPeerAXWords([]string{"ssh", "-t", "winbox"}, "attach", "rem-1", "--args", "it's ok")...),
			wantMatch: true,
		},
		{
			name:      "pwsh legacy",
			host:      pwshHost,
			argv:      append([]string{"ssh", "-t", "winbox"}, pwshHost.AXWords("attach", "rem-1", "--args", "it's ok")...),
			wantMatch: true,
		},
		{
			name:      "custom non-ssh marked rejected",
			host:      customHost,
			argv:      []string{"bridge", "box", "env AX_ORIGIN_CLIENT=ssh:peer 'ax'", "'attach'", "'rem-1'"},
			wantMatch: false,
		},
	} {
		t.Run("exact/"+tc.name, func(t *testing.T) {
			ep := RemoteEndpointTag(tc.host)
			p := Pane{
				ID:       "%1",
				Cmd:      tc.argv[0],
				Tag:      tc.host.Name + "/rem-1",
				Endpoint: ep,
			}
			spec, needPS, _ := prepareTmuxForegroundWithSpecForConfig(&p, map[string]bool{"claude": true}, nil, []config.Host{tc.host})
			if !needPS {
				t.Fatalf("expected needPS=true for %s", tc.name)
			}
			processArgvFn = func(pid int) []string {
				if pid == 901 {
					return tc.argv
				}
				return nil
			}
			listing := "901 500 500 " + strings.Join(tc.argv, " ") + "\n"
			applyTmuxForegroundListingDetailWithSpecForConfig(&p, listing, map[string]bool{"claude": true}, nil, spec)
			gotMatch := p.SessionID == tc.host.Name+"/rem-1"
			if gotMatch != tc.wantMatch {
				t.Fatalf("exact %s: SessionID=%q (matched=%v), want matched=%v", tc.name, p.SessionID, gotMatch, tc.wantMatch)
			}
		})
	}

	// Flattened ps fallback (!exactArgv): marked and legacy unmarked POSIX & pwsh
	// produce unverified candidate instead of dropping ownership, while spoofed env does not.
	processArgvFn = func(int) []string { return nil }
	for _, tc := range []struct {
		name      string
		host      config.Host
		cmd       string
		psLine    string
		wantUnver bool
	}{
		{
			name:      "posix marked fallback",
			host:      posixHost,
			cmd:       "ssh",
			psLine:    "902 500 500 ssh -t devbox env AX_ORIGIN_CLIENT=ssh:peer 'ax' 'attach' 'rem-1' '--args' ''\n",
			wantUnver: true,
		},
		{
			name:      "posix legacy fallback",
			host:      posixHost,
			cmd:       "ssh",
			psLine:    "902 500 500 ssh -t devbox 'ax' 'attach' 'rem-1' '--yolo'\n",
			wantUnver: true,
		},
		{
			name:      "posix spoofed fallback",
			host:      posixHost,
			cmd:       "ssh",
			psLine:    "902 500 500 ssh -t devbox env FOO=1 'ax' 'attach' 'rem-1'\n",
			wantUnver: false,
		},
		{
			name:      "pwsh marked fallback with doubled quote",
			host:      pwshHost,
			cmd:       "ssh",
			psLine:    "903 500 500 ssh -t winbox $env:AX_ORIGIN_CLIENT='ssh:peer'; & 'ax' 'attach' 'rem-1' '--args' 'it''s ok'\n",
			wantUnver: true,
		},
		{
			name:      "pwsh legacy fallback with doubled quote",
			host:      pwshHost,
			cmd:       "ssh",
			psLine:    "903 500 500 ssh -t winbox & 'ax' 'attach' 'rem-1' '--args' 'it''s ok'\n",
			wantUnver: true,
		},
	} {
		t.Run("flattened/"+tc.name, func(t *testing.T) {
			p := Pane{
				ID:       "%2",
				Cmd:      tc.cmd,
				Tag:      tc.host.Name + "/rem-1",
				Endpoint: RemoteEndpointTag(tc.host),
			}
			spec, _, _ := prepareTmuxForegroundWithSpecForConfig(&p, map[string]bool{"claude": true}, nil, []config.Host{tc.host})
			_, unv, _ := applyTmuxForegroundListingDetailWithSpecForConfig(&p, tc.psLine, map[string]bool{"claude": true}, nil, spec)
			gotUnver := slices.Contains(unv, tc.host.Name+"/rem-1")
			if gotUnver != tc.wantUnver {
				t.Fatalf("flattened %s: unverified=%v (want %v)", tc.name, unv, tc.wantUnver)
			}
		})
	}
}

func TestSSHPeerPolicyForeignRemoteAttach(t *testing.T) {
	otherHost := config.Host{Name: "devbox", Transport: "ssh host-b", Shell: "posix"}
	validStarts := []string{
		`'ssh' '-t' 'host-a' 'env AX_ORIGIN_CLIENT=ssh:peer '\''ax'\''' ''\''attach'\''' ''\''rem-1'\'''`,
		`'ssh' '-t' 'host-a' 'env AX_ORIGIN_CLIENT=ssh:peer '\''ax'\''' ''\''attach'\''' ''\''rem-1'\''' ''\''--args'\''' ''\'''\'''`,
		`'ssh' '-t' 'host-a' '$env:AX_ORIGIN_CLIENT='\''ssh:peer'\''; & '\''ax'\''' ''\''attach'\''' ''\''rem-1'\'''`,
	}
	for _, start := range validStarts {
		if !startHasForeignRemoteAttach(start, "ssh", "rem-1", []config.Host{otherHost}, "devbox") {
			t.Errorf("expected marked foreign SSH attach to match: %s", start)
		}
	}
	rejectedStarts := []string{
		`'ssh' '-t' 'host-a' 'env FOO=1 '\''ax'\''' ''\''attach'\''' ''\''rem-1'\'''`,
		`'ssh' '-t' 'host-a' 'env AX_ORIGIN_CLIENT=evil '\''ax'\''' ''\''attach'\''' ''\''rem-1'\'''`,
		`'ssh' '-t' 'host-a' '$env:AX_ORIGIN_CLIENT='\''ssh:peer'\''; calc; & '\''ax'\''' ''\''attach'\''' ''\''rem-1'\'''`,
	}
	for _, start := range rejectedStarts {
		if startHasForeignRemoteAttach(start, "ssh", "rem-1", []config.Host{otherHost}, "devbox") {
			t.Errorf("expected spoofed foreign SSH attach to be rejected: %s", start)
		}
	}
}

func TestSSHPeerPolicyHerdrZellijAndTernMatchers(t *testing.T) {
	posixHost := config.Host{Name: "devbox", Transport: "ssh devbox", Shell: "posix"}
	pwshHost := config.Host{Name: "winbox", Transport: "ssh winbox", Shell: "pwsh"}
	customHost := config.Host{Name: "bridge", Transport: "bridge box", Shell: "posix"}

	t.Run("herdr flattened", func(t *testing.T) {
		pFields, _, _ := posixHost.TransportFields(true)
		wFields, _, _ := pwshHost.TransportFields(true)
		cFields, _, _ := customHost.TransportFields(true)

		for _, line := range []string{
			"ssh -t devbox env AX_ORIGIN_CLIENT=ssh:peer 'ax' 'attach' 'rem-1' '--args' ''",
			"ssh -t devbox 'ax' 'attach' 'rem-1' '--args' ''",
			"ssh -t devbox env AX_ORIGIN_CLIENT=ssh:peer ax attach rem-1",
		} {
			if !flattenedRemoteTransportMatchesWithArgv0(line, pFields, posixHost, "rem-1", "") {
				t.Errorf("herdr posix flattened missed: %s", line)
			}
		}
		if flattenedRemoteTransportMatchesWithArgv0("ssh -t devbox env FOO=1 'ax' 'attach' 'rem-1'", pFields, posixHost, "rem-1", "") {
			t.Error("herdr posix flattened matched spoofed env")
		}
		for _, line := range []string{
			"ssh -t winbox $env:AX_ORIGIN_CLIENT='ssh:peer'; & 'ax' 'attach' 'rem-1' '--args' ''",
			"ssh -t winbox & 'ax' 'attach' 'rem-1' '--args' ''",
		} {
			if !flattenedRemoteTransportMatchesWithArgv0(line, wFields, pwshHost, "rem-1", "") {
				t.Errorf("herdr pwsh flattened missed: %s", line)
			}
		}
		if flattenedRemoteTransportMatchesWithArgv0("bridge box env AX_ORIGIN_CLIENT=ssh:peer 'ax' 'attach' 'rem-1'", cFields, customHost, "rem-1", "") {
			t.Error("herdr custom non-ssh matched SSH marker")
		}
	})

	t.Run("zellij transport text", func(t *testing.T) {
		pFields, _, _ := posixHost.TransportFields(true)
		wFields, _, _ := pwshHost.TransportFields(true)
		markedPosix := `'ssh' '-t' 'devbox' 'env AX_ORIGIN_CLIENT=ssh:peer '\''ax'\''' ''\''attach'\''' ''\''rem-1'\''' ''\''--args'\''' ''\'''\'''`
		legacyPosix := `'ssh' '-t' 'devbox' ''\''ax'\''' ''\''attach'\''' ''\''rem-1'\''' ''\''--args'\''' ''\'''\'''`
		for _, raw := range []string{markedPosix, legacyPosix} {
			if ok, _ := zellijTextMatchesTransport(raw, pFields, pFields, pFields, false, posixHost, "rem-1", "", false); !ok {
				t.Errorf("zellij posix missed: %s", raw)
			}
		}
		markedPwsh := `'ssh' '-t' 'winbox' '$env:AX_ORIGIN_CLIENT='\''ssh:peer'\''; & '\''ax'\''' ''\''attach'\''' ''\''rem-1'\'''`
		legacyPwsh := `'ssh' '-t' 'winbox' '& '\''ax'\''' ''\''attach'\''' ''\''rem-1'\'''`
		for _, raw := range []string{markedPwsh, legacyPwsh} {
			if ok, _ := zellijTextMatchesTransport(raw, wFields, wFields, wFields, false, pwshHost, "rem-1", "", false); !ok {
				t.Errorf("zellij pwsh missed: %s", raw)
			}
		}
	})

	t.Run("tern sshAttach matcher", func(t *testing.T) {
		for _, tc := range []struct {
			host config.Host
			dest string
		}{
			{posixHost, "devbox"},
			{pwshHost, "winbox"},
		} {
			fields := []string{"ssh", "-t", tc.dest}
			a := sshAttach{host: tc.host, id: "rem-1", fields: fields}
			marked := append(slices.Clone(fields), tc.host.SSHPeerAXWords(fields, "attach", "rem-1", "--args", "")...)
			legacy := append(slices.Clone(fields), tc.host.AXWords("attach", "rem-1", "--args", "")...)
			if !a.matches(marked) {
				t.Errorf("%s sshAttach.matches missed marked argv: %q", tc.host.Name, marked)
			}
			if !a.matches(legacy) {
				t.Errorf("%s sshAttach.matches missed legacy argv: %q", tc.host.Name, legacy)
			}
			spoof := append(slices.Clone(fields), "env FOO=1 'ax'", "'attach'", "'rem-1'")
			if a.matches(spoof) {
				t.Errorf("%s sshAttach.matches accepted spoofed env: %q", tc.host.Name, spoof)
			}
		}
	})
}
