package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/meta"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/service"
	"github.com/agentswitch-org/ax/internal/session"
)

func TestHasLeadingFlag(t *testing.T) {
	cases := []struct {
		args []string
		want bool
	}{
		{[]string{"--detach", "--dir", "/tmp", "codex"}, true},
		{[]string{"--dir", "/tmp", "--detach", "codex"}, true},
		{[]string{"--parent", delegateParent, "--detach", "claude"}, true},
		{[]string{"--parent", "--detach", "claude"}, false},
		{[]string{"codex", "--detach"}, false},
		{[]string{"--", "--detach"}, false},
		{[]string{"--dir=/tmp", "codex"}, false},
	}
	for _, tc := range cases {
		if got := hasLeadingFlag(tc.args, "--detach"); got != tc.want {
			t.Fatalf("hasLeadingFlag(%v) = %v, want %v", tc.args, got, tc.want)
		}
	}
}

const delegateParent = "019b01de-801a-7654-a241-06f3456789ab"

type delegateMux struct {
	cliRestoreMux
	handle, command string
	nativeID        string
	seed            bool
}

func (m *delegateMux) Open(dir, title, command, id, target string, focus bool) error {
	m.handle, m.command = id, command
	actual := id
	if m.nativeID != "" {
		actual = m.nativeID
	}
	m.inv.Panes = []mux.Pane{{
		Location: mux.Location{Instance: "1", SessionID: "$1", WindowID: "@2"},
		ID:       "%3", Agent: "codex", Tag: id, SessionID: actual, SessionVerified: true,
	}}
	if m.seed {
		return meta.Save(actual, meta.Meta{Name: "review", Labels: []string{"team=red", "ax.parent=old"}})
	}
	return nil
}

func delegateConfig(t *testing.T, extra string) config.Config {
	t.Helper()
	root := t.TempDir()
	t.Setenv("HOME", root)
	t.Setenv("XDG_STATE_HOME", root)
	t.Setenv("AX_SESSION_ID", delegateParent)
	t.Setenv("AX_CONFIG", filepath.Join(root, "config.toml"))
	if err := os.WriteFile(os.Getenv("AX_CONFIG"), []byte("mux='none'\nauto_stores=false\n"+extra), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

func TestDetachedDelegateValidation(t *testing.T) {
	cfg := delegateConfig(t, "[advanced]\ntag_delegates=false")
	dir := t.TempDir()
	for _, parent := range []string{"", " ", "last", "a title", "019b01de", "../id", "worker/" + delegateParent,
		"pane-00112233445566778899aabb", "proc-00112233445566778899aabb", "ses_12345678\n", "ses_12345678=bad",
		"00000000-0000-0000-0000-000000000000", delegateParent + " ", "--yolo"} {
		for _, args := range [][]string{{"--parent", parent}, {"--parent=" + parent}} {
			m := &delegateMux{}
			var out, stderr bytes.Buffer
			argv := append([]string{"--detach", "--dir", dir}, args...)
			if code := runDetachedNew(cfg, m, append(argv, "claude"), &out, &stderr); code != 2 || !strings.Contains(stderr.String(), "--parent") || m.handle != "" {
				t.Fatalf("%q: code=%d launch=%q stderr=%s", args, code, m.handle, &stderr)
			}
		}
	}
	for _, args := range [][]string{{"--parent"}, {"--parent", delegateParent, "--parent=" + delegateParent, "claude"}, {"--parent", delegateParent, "shell"}} {
		var out, stderr bytes.Buffer
		m := &delegateMux{}
		if code := runDetachedNew(cfg, m, append([]string{"--detach", "--dir", dir}, args...), &out, &stderr); code != 2 || m.command != "" {
			t.Fatalf("%q: code=%d launch=%q stderr=%s", args, code, m.command, &stderr)
		}
	}
}

func TestDetachedDelegateLabels(t *testing.T) {
	for _, tc := range []struct {
		name, config, nativeID, want string
		args                         []string
	}{
		{"explicit", "", "", delegateParent, []string{"--parent", delegateParent, "claude"}},
		{"native handle", "[advanced]\ntag_delegates=true", "019b01de-801a-7654-a241-06f3456789ac", "ses_abc12345", []string{"--parent=ses_abc12345", "codex"}},
		{"disabled", "[advanced]\ntag_delegates=false", "", "", []string{"--parent", delegateParent, "claude"}},
		{"ordinary", "", "", "", []string{"claude"}},
		{"harness argument", "", "", "", []string{"claude", "--", "--parent", delegateParent}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := delegateConfig(t, tc.config)
			m := &delegateMux{nativeID: tc.nativeID, seed: tc.want != ""}
			var out, stderr bytes.Buffer
			args := append([]string{"--detach", "--dir", t.TempDir()}, tc.args...)
			if code := runDetachedNew(cfg, m, args, &out, &stderr); code != 0 {
				t.Fatalf("exit %d: %s", code, &stderr)
			}
			id := strings.TrimSpace(out.String())
			if tc.nativeID != "" {
				if id != tc.nativeID || meta.Load(m.handle).Labels != nil {
					t.Fatalf("ID=%q, handle=%q, expected native ID %q only", id, m.handle, tc.nativeID)
				}
			} else if id == "" || id != m.handle || !strings.Contains(m.command, id) {
				t.Fatalf("ID=%q, launch=%q, command=%q", id, m.handle, m.command)
			}
			if strings.Contains(m.command, "--parent") != (tc.name == "harness argument") {
				t.Fatalf("wrong harness arguments: %s", m.command)
			}
			got := meta.Load(id)
			if tc.want == "" {
				if len(got.Labels) != 0 {
					t.Fatalf("unexpected labels: %v", got.Labels)
				}
			} else if got.Name != "review" || !slices.Equal(got.Labels, []string{"team=red", "ax.parent=" + tc.want}) {
				t.Fatalf("metadata = %+v", got)
			}
		})
	}
}

func TestDetachedDelegateTagFailure(t *testing.T) {
	cfg := delegateConfig(t, "")
	state := filepath.Join(os.Getenv("XDG_STATE_HOME"), "ax")
	if err := os.MkdirAll(state, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(state, "meta"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	m := &delegateMux{}
	var out, stderr bytes.Buffer
	args := []string{"--detach", "--dir", t.TempDir(), "--parent", delegateParent, "claude"}
	if code := runDetachedNew(cfg, m, args, &out, &stderr); code != 1 || m.handle == "" || strings.TrimSpace(out.String()) != m.handle ||
		!strings.Contains(stderr.String(), m.handle) || !strings.Contains(stderr.String(), "ax.parent") || !strings.Contains(stderr.String(), "do not retry") {
		t.Fatalf("exit %d, handle=%q stdout=%q stderr=%q", code, m.handle, &out, &stderr)
	}
}

func TestDetachedDelegatePeer(t *testing.T) {
	if os.Getenv("AX_TEST_DELEGATE_PEER") == "1" {
		cfg, err := config.Load()
		if err != nil {
			t.Fatal(err)
		}
		os.Exit(runDetachedNew(cfg, &delegateMux{}, os.Args[slices.Index(os.Args, "--")+2:], os.Stdout, os.Stderr))
	}
	if runtime.GOOS == "windows" {
		t.Skip("POSIX loopback transport")
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("AX_TEST_EXE", exe)
	for _, mode := range []string{"enabled", "disabled", "failure"} {
		t.Run(mode, func(t *testing.T) {
			peer := t.TempDir()
			launcher := filepath.Join(peer, "ax")
			script := `#!/bin/sh
[ "$1" = new ] || exit 2
export AX_TEST_DELEGATE_PEER=1 AX_CONFIG="$0.toml" XDG_STATE_HOME="$0.state"
exec "$AX_TEST_EXE" -test.run=^TestDetachedDelegatePeer$ -- "$@"
`
			if err := os.WriteFile(launcher, []byte(script), 0700); err != nil {
				t.Fatal(err)
			}
			peerConfig := "mux='none'\nauto_stores=false\n"
			if mode == "disabled" {
				peerConfig += "[advanced]\ntag_delegates=false\n"
			}
			if err := os.WriteFile(launcher+".toml", []byte(peerConfig), 0600); err != nil {
				t.Fatal(err)
			}
			if mode == "failure" {
				if err := os.WriteFile(launcher+".state", nil, 0600); err != nil {
					t.Fatal(err)
				}
			}
			cfg := delegateConfig(t, fmt.Sprintf("[[host]]\nname='worker'\ntransport='env'\nraw_argv=true\nax=%q", launcher))
			var out, stderr bytes.Buffer
			args := []string{"--detach", "--host", "worker", "--json", "--dir", peer, "--parent", delegateParent, "claude"}
			code := runDetachedNew(cfg, mux.New("none"), args, &out, &stderr)
			var res service.LaunchResult
			if err := json.Unmarshal(out.Bytes(), &res); err != nil || res.Host != "worker" || res.ID == "" || meta.Load(res.ID).Labels != nil {
				t.Fatalf("invalid remote identity or local write: exit=%d stdout=%q stderr=%q", code, &out, &stderr)
			}
			if mode == "failure" {
				if code != 1 || !strings.Contains(stderr.String(), "worker/"+res.ID) || !strings.Contains(stderr.String(), "do not retry") {
					t.Fatalf("lost remote failure: exit=%d stderr=%q", code, &stderr)
				}
				return
			}
			t.Setenv("XDG_STATE_HOME", launcher+".state")
			want := delegateParent
			if mode == "disabled" {
				want = ""
			}
			if got := session.LabelValue(meta.Load(res.ID).Labels, "ax.parent"); code != 0 || got != want {
				t.Fatalf("exit=%d peer label=%q want=%q stderr=%q", code, got, want, &stderr)
			}
		})
	}
}

func TestDetachedRemoteVerbsValidation(t *testing.T) {
	cfg := config.Default()
	cfg.Mux = "none"
	m := mux.New("none")

	var out, errBuf bytes.Buffer
	if code := runDetachedNew(cfg, m, []string{"--detach"}, &out, &errBuf); code != 2 {
		t.Fatalf("runDetachedNew(missing args) = %d, want 2 (stderr=%q)", code, errBuf.String())
	}
	errBuf.Reset()
	if code := runDetachedNew(cfg, m, []string{"--detach", "--bogus", "codex"}, &out, &errBuf); code != 2 || !strings.Contains(errBuf.String(), "unknown flag") {
		t.Fatalf("runDetachedNew(unknown flag) = %d stderr=%q", code, errBuf.String())
	}

	errBuf.Reset()
	if code := runDetachedAttach(cfg, m, []string{"--detach"}, &out, &errBuf); code != 2 {
		t.Fatalf("runDetachedAttach(missing id) = %d, want 2 (stderr=%q)", code, errBuf.String())
	}
	errBuf.Reset()
	if code := runDetachedAttach(cfg, m, []string{"--detach", "one", "two"}, &out, &errBuf); code != 2 {
		t.Fatalf("runDetachedAttach(extra arg) = %d, want 2 (stderr=%q)", code, errBuf.String())
	}

	errBuf.Reset()
	if code := runPermissionsCommand(cfg, m, []string{"abc"}, &out, &errBuf); code != 2 {
		t.Fatalf("runPermissionsCommand(missing mode) = %d, want 2 (stderr=%q)", code, errBuf.String())
	}
	errBuf.Reset()
	if code := runPermissionsCommand(cfg, m, []string{"abc", "maybe"}, &out, &errBuf); code != 2 || !strings.Contains(errBuf.String(), `"on" or "off"`) {
		t.Fatalf("runPermissionsCommand(bad mode) = %d stderr=%q", code, errBuf.String())
	}

	// Conflicting --host vs host/id must fail with exit code 2.
	errBuf.Reset()
	if code := runDetachedAttach(cfg, m, []string{"--detach", "--host", "worker-a", "worker-b/abc"}, &out, &errBuf); code != 2 || !strings.Contains(errBuf.String(), "conflicting hosts") {
		t.Fatalf("runDetachedAttach(conflicting host) = %d stderr=%q", code, errBuf.String())
	}
	errBuf.Reset()
	if code := runPermissionsCommand(cfg, m, []string{"--host", "worker-a", "worker-b/abc", "on"}, &out, &errBuf); code != 2 || !strings.Contains(errBuf.String(), "conflicting hosts") {
		t.Fatalf("runPermissionsCommand(conflicting host) = %d stderr=%q", code, errBuf.String())
	}
	// --host local must resolve to local (not "local/<id>").
	if id, remote, err := resolveDetachedHostID("local", "abc-123"); err != nil || remote || id != "abc-123" {
		t.Fatalf("resolveDetachedHostID(local, abc-123) = (%q, %v, %v), want (abc-123, false, nil)", id, remote, err)
	}
	if _, _, err := resolveDetachedHostID("", "local/abc-123"); err == nil {
		t.Fatalf("resolveDetachedHostID(\"\", local/abc-123) should fail")
	}
}

func TestExampleDeployConfigsValid(t *testing.T) {
	for _, tc := range []struct {
		name     string
		relPath  string
		wantMux  string
		minHosts int
	}{
		{"k8s-gateway", filepath.Join("..", "..", "examples", "deploy", "k8s", "config.toml"), "none", 2},
		{"systemd-worker", filepath.Join("..", "..", "examples", "deploy", "systemd", "config.toml"), "tmux", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("AX_CONFIG", tc.relPath)
			cfg, err := config.Load()
			if err != nil {
				t.Fatalf("load %s config.toml: %v", tc.name, err)
			}
			if err := cfg.Server.Validate(); err != nil {
				t.Fatalf("validate %s [server] config: %v", tc.name, err)
			}
			if cfg.Mux != tc.wantMux {
				t.Fatalf("%s mux = %q, want %q", tc.name, cfg.Mux, tc.wantMux)
			}
			if len(cfg.Hosts) < tc.minHosts {
				t.Fatalf("%s hosts = %d, want >= %d", tc.name, len(cfg.Hosts), tc.minHosts)
			}
			if cfg.Server.SSO.HasHeader() {
				t.Fatalf("%s default config must not enable trusted-header SSO out of the box", tc.name)
			}
			for _, h := range cfg.Hosts {
				if !strings.Contains(h.Transport, "StrictHostKeyChecking=yes") {
					t.Fatalf("host %q transport should enforce StrictHostKeyChecking=yes: %q", h.Name, h.Transport)
				}
			}
		})
	}
}

func TestHasAttachFlagBeforeAndAfterID(t *testing.T) {
	if !hasAttachFlag([]string{"--detach", "sess-1"}, "--detach") {
		t.Fatal("failed to detect --detach before ID")
	}
	if !hasAttachFlag([]string{"sess-1", "--detach"}, "--detach") {
		t.Fatal("failed to detect --detach after ID")
	}
	if hasAttachFlag([]string{"sess-1", "--args", "--detach"}, "--detach") {
		t.Fatal("--detach inside --args value must not trigger detached attach")
	}
	if hasAttachFlag([]string{"--", "--detach"}, "--detach") {
		t.Fatal("--detach after -- must not trigger detached attach")
	}
}
