package config

import (
	"slices"
	"strings"
	"testing"
)

func TestSSHPeerPolicyMarkerHelpers(t *testing.T) {
	t.Run("IsSSHTransport", func(t *testing.T) {
		posix := Host{Name: "box", Shell: "posix"}
		raw := Host{Name: "raw", RawArgv: true}
		for _, tc := range []struct {
			name   string
			host   Host
			fields []string
			want   bool
		}{
			{"direct ssh", posix, []string{"ssh", "-t", "box"}, true},
			{"absolute ssh", posix, []string{"/usr/bin/ssh", "box"}, true},
			{"windows ssh.exe", posix, []string{`C:\Windows\System32\OpenSSH\ssh.exe`, "box"}, true},
			{"env wrapped ssh", posix, []string{"env", "FOO=1", "ssh", "box"}, true},
			{"env -i ssh", posix, []string{"env", "-i", "ssh", "box"}, true},
			{"raw argv ssh", raw, []string{"ssh", "-t", "box"}, false},
			{"kubectl", posix, []string{"kubectl", "exec", "-it", "pod", "--"}, false},
			{"wrapper non-ssh", posix, []string{"mywrap", "ssh", "box"}, false},
			{"empty", posix, nil, false},
		} {
			if got := tc.host.IsSSHTransport(tc.fields); got != tc.want {
				t.Errorf("%s: IsSSHTransport(%q) = %v, want %v", tc.name, tc.fields, got, tc.want)
			}
		}
	})

	t.Run("SSHPeerAXWords stable and transport-scoped", func(t *testing.T) {
		posix := Host{Name: "box", Transport: "ssh box", Shell: "posix"}
		first := posix.SSHPeerAXWords([]string{"ssh", "-t", "box"}, "attach", "rem-1", "--args", "")
		second := posix.SSHPeerAXWords([]string{"ssh", "-t", "box"}, "attach", "rem-1", "--args", "")
		wantPosix := []string{"env AX_ORIGIN_CLIENT=ssh:peer 'ax'", "'attach'", "'rem-1'", "'--args'", "''"}
		if !slices.Equal(first, wantPosix) || !slices.Equal(first, second) {
			t.Fatalf("posix SSHPeerAXWords = %q / %q, want stable %q", first, second, wantPosix)
		}

		envWrapped := posix.SSHPeerAXWords([]string{"env", "FOO=1", "ssh", "box"}, "attach", "rem-1")
		if envWrapped[0] != "env AX_ORIGIN_CLIENT=ssh:peer 'ax'" {
			t.Fatalf("env-wrapped SSHPeerAXWords[0] = %q", envWrapped[0])
		}

		pwsh := Host{Name: "win", Transport: "ssh win", Shell: "pwsh"}
		pwshFirst := pwsh.SSHPeerAXWords([]string{"ssh", "-t", "win"}, "attach", "rem-1")
		pwshSecond := pwsh.SSHPeerAXWords([]string{"ssh", "-t", "win"}, "attach", "rem-1")
		wantPwsh := []string{"$env:AX_ORIGIN_CLIENT='ssh:peer'; & 'ax'", "'attach'", "'rem-1'"}
		if !slices.Equal(pwshFirst, wantPwsh) || !slices.Equal(pwshFirst, pwshSecond) {
			t.Fatalf("pwsh SSHPeerAXWords = %q / %q, want stable %q", pwshFirst, pwshSecond, wantPwsh)
		}

		raw := Host{Name: "raw", Transport: "ssh box", RawArgv: true}
		if got := raw.SSHPeerAXWords([]string{"ssh", "box"}, "attach", "rem-1"); !slices.Equal(got, []string{"ax", "attach", "rem-1"}) {
			t.Fatalf("raw_argv unexpectedly modified: %q", got)
		}
		if got := raw.PrefixSSHPeerPolicy([]string{"ax", "attach", "rem-1"}); !slices.Equal(got, []string{"ax", "attach", "rem-1"}) {
			t.Fatalf("raw_argv PrefixSSHPeerPolicy modified: %q", got)
		}

		custom := Host{Name: "bridge", Transport: "bridge box", Shell: "posix"}
		if got := custom.SSHPeerAXWords([]string{"bridge", "box"}, "attach", "rem-1"); !slices.Equal(got, []string{"'ax'", "'attach'", "'rem-1'"}) {
			t.Fatalf("non-SSH transport unexpectedly marked: %q", got)
		}
	})

	t.Run("IsSSHPeerPolicyOrigin", func(t *testing.T) {
		hex32 := strings.Repeat("a", 32)
		for _, okVal := range []string{
			SSHPeerPolicyOrigin,
			"ssh:cli." + hex32,
			"ssh:web." + hex32,
			"ssh:http." + hex32,
			"ssh:mcp." + hex32,
			"ssh:acp." + hex32,
			"ssh:rpc." + hex32,
			"ssh:ssh." + hex32,
		} {
			if !IsSSHPeerPolicyOrigin(okVal) {
				t.Errorf("IsSSHPeerPolicyOrigin(%q) = false, want true", okVal)
			}
		}
		for _, badVal := range []string{
			"",
			"peer",
			"ssh:",
			"ssh:other",
			"cli." + hex32,
			"ssh:cli.deadbeef",
			"ssh:cli." + strings.Repeat("A", 32),
			"ssh:unknown." + hex32,
			"ssh:peer;id",
		} {
			if IsSSHPeerPolicyOrigin(badVal) {
				t.Errorf("IsSSHPeerPolicyOrigin(%q) = true, want false", badVal)
			}
		}
	})

	t.Run("Strip helpers", func(t *testing.T) {
		hex32 := strings.Repeat("0", 32)
		if got, ok := StripSSHPeerPolicyPosixArgv([]string{"env", "AX_ORIGIN_CLIENT=ssh:peer", "ax", "attach", "s1"}); !ok || !slices.Equal(got, []string{"ax", "attach", "s1"}) {
			t.Fatalf("StripSSHPeerPolicyPosixArgv valid = (%q, %v)", got, ok)
		}
		if got, ok := StripSSHPeerPolicyPosixArgv([]string{"env", "AX_ORIGIN_CLIENT=ssh:cli." + hex32, "ax", "attach", "s1"}); !ok || !slices.Equal(got, []string{"ax", "attach", "s1"}) {
			t.Fatalf("StripSSHPeerPolicyPosixArgv caller ref = (%q, %v)", got, ok)
		}
		for _, bad := range [][]string{
			{"env", "FOO=1", "ax", "attach", "s1"},
			{"env", "AX_ORIGIN_CLIENT=evil", "ax", "attach", "s1"},
			{"env", "AX_ORIGIN_CLIENT=ssh:peer"},
			{"ax", "attach", "s1"},
		} {
			if _, ok := StripSSHPeerPolicyPosixArgv(bad); ok {
				t.Errorf("StripSSHPeerPolicyPosixArgv(%q) unexpectedly succeeded", bad)
			}
		}

		if got, ok := StripSSHPeerPolicyPosixPrefix("env AX_ORIGIN_CLIENT=ssh:peer 'ax' 'attach' 's1'"); !ok || got != "'ax' 'attach' 's1'" {
			t.Fatalf("StripSSHPeerPolicyPosixPrefix valid = (%q, %v)", got, ok)
		}
		for _, bad := range []string{
			"env FOO=1 'ax' 'attach' 's1'",
			"env AX_ORIGIN_CLIENT=ssh:bad 'ax' 'attach' 's1'",
			"env AX_ORIGIN_CLIENT=ssh:peer",
			"env AX_ORIGIN_CLIENT=ssh:peer   ",
		} {
			if _, ok := StripSSHPeerPolicyPosixPrefix(bad); ok {
				t.Errorf("StripSSHPeerPolicyPosixPrefix(%q) unexpectedly succeeded", bad)
			}
		}

		if got, ok := StripSSHPeerPolicyPwshPrefix("$env:AX_ORIGIN_CLIENT='ssh:peer'; & 'ax' 'attach' 's1'"); !ok || got != "& 'ax' 'attach' 's1'" {
			t.Fatalf("StripSSHPeerPolicyPwshPrefix valid = (%q, %v)", got, ok)
		}
		if got, ok := StripSSHPeerPolicyPwshPrefix("$env:AX_ORIGIN_CLIENT='ssh:cli." + hex32 + "'; & 'ax' 'attach' 's1'"); !ok || got != "& 'ax' 'attach' 's1'" {
			t.Fatalf("StripSSHPeerPolicyPwshPrefix caller ref = (%q, %v)", got, ok)
		}
		for _, bad := range []string{
			"$env:FOO='ssh:peer'; & 'ax' 'attach' 's1'",
			"$env:AX_ORIGIN_CLIENT='evil'; & 'ax' 'attach' 's1'",
			"$env:AX_ORIGIN_CLIENT='ssh:peer';& 'ax' 'attach' 's1'",
			"$env:AX_ORIGIN_CLIENT='ssh:peer';\n& 'ax' 'attach' 's1'",
			"$env:AX_ORIGIN_CLIENT='ssh:peer';   ",
		} {
			if _, ok := StripSSHPeerPolicyPwshPrefix(bad); ok {
				t.Errorf("StripSSHPeerPolicyPwshPrefix(%q) unexpectedly succeeded", bad)
			}
		}
	})
}
