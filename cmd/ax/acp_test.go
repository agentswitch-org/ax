package main

import (
	"bytes"
	"io"
	"path/filepath"
	"strings"
	"testing"

	"github.com/agentswitch-org/ax/internal/config"
)

func TestACPCommand(t *testing.T) {
	root := t.TempDir()
	for _, key := range append(config.StoreEnvironmentKeys(), "HOME", "XDG_CONFIG_HOME", "XDG_RUNTIME_DIR", "XDG_STATE_HOME", "XDG_DATA_HOME", "XDG_CACHE_HOME") {
		t.Setenv(key, root)
	}
	t.Setenv("AX_CONFIG", filepath.Join(root, "config.toml"))
	var out, stderr bytes.Buffer
	run := func(args ...string) int {
		out.Reset()
		stderr.Reset()
		in := strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":1}}
{"jsonrpc":"2.0","id":2,"method":"session/new","params":{"cwd":"/tmp","mcpServers":[]}}
`)
		return runACPCommand(args, io.NopCloser(in), &out, &stderr)
	}
	const id = "b28a1597-12e6-440e-842c-58986c28b27b"
	if action, _, _ := classifyCmd([]string{"acp", id}, cfgWithDefault("pi")); action != actionVerb {
		t.Fatal("ACP fell through to a harness")
	}
	if !strings.Contains(captureUsage(t), "ax acp") || run("--help") != 0 {
		t.Fatal("missing ACP help")
	}
	for _, want := range []string{
		"Supported ACP v1 subset only",
		"external servers",
		"session/load",
		"canonical active Session project directory",
		"Forwarded MCP servers",
		"confirmed turn",
	} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("ACP help missing %q:\n%s", want, out.String())
		}
	}
	for _, input := range [][]string{nil, {id[:12]}, {"host/" + id}, {id, id}, {"pane-1"}} {
		if run(input...) != 2 || out.Len() != 0 {
			t.Fatal("accepted invalid invocation", input, out.String())
		}
	}
	if run(id) != 0 || strings.Count(out.String(), "\n") != 2 || !strings.Contains(out.String(), `"protocolVersion":1`) || !strings.Contains(out.String(), `"loadSession":false`) || !strings.Contains(out.String(), `"error"`) || stderr.Len() != 0 {
		t.Fatal("stale ID should advertise loadSession=false and fail session/new without auto-launch", out.String(), stderr.String())
	}
}
