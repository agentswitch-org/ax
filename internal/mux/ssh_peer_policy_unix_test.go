//go:build darwin || linux

package mux

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/agentswitch-org/ax/internal/config"
)

func TestSSHPeerPolicySplitHandoffAttach(t *testing.T) {
	binDir := t.TempDir()
	sshBin := filepath.Join(binDir, "ssh")
	if err := os.WriteFile(sshBin, []byte("#!/bin/sh\nexit 0\n"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	for _, tc := range []struct {
		name       string
		shell      string
		wantMarker string
	}{
		{"posix", "posix", "env AX_ORIGIN_CLIENT=ssh:peer 'ax'"},
		{"pwsh", "pwsh", "$env:AX_ORIGIN_CLIENT='ssh:peer'; & 'ax'"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := config.Host{Name: "peer", Transport: sshBin + " box", Shell: tc.shell}

			cleanArgv, err := resolvePeerAttachArgv(h, "rem-1", "clean")
			if err != nil {
				t.Fatalf("resolvePeerAttachArgv clean: %v", err)
			}
			cleanRepeat, err := resolvePeerAttachArgv(h, "rem-1", "clean")
			if err != nil || !slices.Equal(cleanArgv, cleanRepeat) {
				t.Fatalf("resolvePeerAttachArgv clean unstable: %q vs %q (err=%v)", cleanArgv, cleanRepeat, err)
			}
			wantClean := []string{sshBin, "-t", "box", tc.wantMarker, "'attach'", "'rem-1'", "'--args'", "''"}
			if !slices.Equal(cleanArgv, wantClean) {
				t.Fatalf("resolvePeerAttachArgv clean = %q, want %q", cleanArgv, wantClean)
			}

			argsArgv, err := resolvePeerAttachArgv(h, "rem-1", "args")
			if err != nil {
				t.Fatalf("resolvePeerAttachArgv args: %v", err)
			}
			wantArgs := []string{sshBin, "-t", "box", tc.wantMarker, "'attach'", "'rem-1'"}
			if !slices.Equal(argsArgv, wantArgs) {
				t.Fatalf("resolvePeerAttachArgv args = %q, want %q", argsArgv, wantArgs)
			}

			fields := []string{sshBin, "-t", "box"}
			for _, variant := range []struct {
				label    string
				argv     []string
				wantMode string
			}{
				{"marked clean", cleanArgv, "clean"},
				{"marked args", argsArgv, "args"},
				{"legacy clean", append(slices.Clone(fields), h.AXWords("attach", "rem-1", "--args", "")...), "clean"},
				{"legacy args", append(slices.Clone(fields), h.AXWords("attach", "rem-1")...), "args"},
			} {
				req, ok := prepareSplitPeerAttach(sshAttach{host: h, id: "rem-1", fields: fields, argv: variant.argv})
				if !ok || req.mode != variant.wantMode || !slices.Equal(req.argv, map[string][]string{"clean": cleanArgv, "args": argsArgv}[variant.wantMode]) {
					t.Fatalf("prepareSplitPeerAttach(%s) = (ok=%v mode=%q argv=%q)", variant.label, ok, req.mode, req.argv)
				}
			}
		})
	}
}
