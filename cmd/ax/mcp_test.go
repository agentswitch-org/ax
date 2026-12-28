package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/agentswitch-org/ax/internal/service"
)

func TestRunMCPCommandFlagsConfigAndScopes(t *testing.T) {
	t.Run("help exits zero", func(t *testing.T) {
		var out, errBuf bytes.Buffer
		if code := runMCPCommand([]string{"--help"}, strings.NewReader(""), &out, &errBuf); code != 0 {
			t.Fatalf("help exit=%d stderr=%s", code, errBuf.String())
		}
		if !strings.Contains(out.String(), "--scopes") || !strings.Contains(out.String(), "--read-only") {
			t.Fatalf("help missing flags: %s", out.String())
		}
	})

	t.Run("invalid flags and scopes exit 2", func(t *testing.T) {
		for _, args := range [][]string{
			{"--unknown"},
			{"--scopes"},
			{"--scopes", "bogus"},
			{"--read-only", "--scopes", "bogus"},
			{"--scopes", ""},
		} {
			var out, errBuf bytes.Buffer
			if code := runMCPCommand(args, strings.NewReader(""), &out, &errBuf); code != 2 {
				t.Errorf("args=%v exit=%d want 2 (stderr=%s)", args, code, errBuf.String())
			}
		}
	})

	runListAndSchema := func(t *testing.T, tomlBody string, args []string) ([]string, service.AXQLSchema) {
		t.Helper()
		dir := t.TempDir()
		cfgPath := filepath.Join(dir, "config.toml")
		if err := os.WriteFile(cfgPath, []byte("auto_stores = false\nmux = \"none\"\n"+tomlBody), 0o600); err != nil {
			t.Fatal(err)
		}
		t.Setenv("AX_CONFIG", cfgPath)
		t.Setenv("XDG_STATE_HOME", dir)

		in := strings.Join([]string{
			`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`,
			`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"ax_query_schema","arguments":{}}}`,
		}, "\n") + "\n"
		var out, errBuf bytes.Buffer
		if code := runMCPCommand(args, strings.NewReader(in), &out, &errBuf); code != 0 {
			t.Fatalf("runMCPCommand(%v) exit=%d stderr=%s", args, code, errBuf.String())
		}
		lines := strings.Split(strings.TrimSpace(out.String()), "\n")
		if len(lines) != 2 {
			t.Fatalf("expected 2 responses, got %d:\n%s", len(lines), out.String())
		}
		var listResp struct {
			Result struct {
				Tools []struct {
					Name string `json:"name"`
				} `json:"tools"`
			} `json:"result"`
		}
		if err := json.Unmarshal([]byte(lines[0]), &listResp); err != nil {
			t.Fatal(err)
		}
		names := make([]string, len(listResp.Result.Tools))
		for i, tool := range listResp.Result.Tools {
			names[i] = tool.Name
		}
		var schemaCall struct {
			Result struct {
				Content []struct {
					Text string `json:"text"`
				} `json:"content"`
				IsError bool `json:"isError"`
			} `json:"result"`
		}
		if err := json.Unmarshal([]byte(lines[1]), &schemaCall); err != nil || schemaCall.Result.IsError || len(schemaCall.Result.Content) != 1 {
			t.Fatalf("schema call failed: %s", lines[1])
		}
		var schema service.AXQLSchema
		if err := json.Unmarshal([]byte(schemaCall.Result.Content[0].Text), &schema); err != nil {
			t.Fatal(err)
		}
		return names, schema
	}

	t.Run("transcript-only reader retains query access without write tools", func(t *testing.T) {
		names, schema := runListAndSchema(t, "", []string{"--scopes", "read,transcript:read"})
		if !schema.ReadOnly || schema.AllowWrite || !slices.Contains(schema.Support.Scopes, service.ScopeTranscriptRead) ||
			!slices.Contains(names, "ax_query") || slices.Contains(names, "ax_send_message") {
			t.Fatalf("unexpected transcript reader tools %v, scopes %v", names, schema.Support.Scopes)
		}
	})

	t.Run("config [mcp] scopes applied by default", func(t *testing.T) {
		names, schema := runListAndSchema(t, "[mcp]\nscopes = [\"read\", \"metadata:write\", \"batch:write\"]\n", nil)
		if !slices.Contains(names, "ax_update_metadata") || slices.Contains(names, "ax_send_message") {
			t.Fatalf("unexpected tools from [mcp].scopes: %v", names)
		}
		if !schema.AllowWrite || !slices.Equal(schema.Support.Scopes, []string{service.ScopeRead, service.ScopeMetadataWrite, service.ScopeBatchWrite}) {
			t.Fatalf("unexpected schema from [mcp].scopes: %+v", schema.Support)
		}
	})

	t.Run("config [mcp] read_only enforced", func(t *testing.T) {
		names, schema := runListAndSchema(t, "[mcp]\nread_only = true\nscopes = [\"all\"]\n", nil)
		if slices.Contains(names, "ax_update_metadata") || slices.Contains(names, "ax_send_message") {
			t.Fatalf("read_only config exposed mutating tools: %v", names)
		}
		if !schema.ReadOnly || schema.AllowWrite {
			t.Fatalf("read_only config advertised writable AXQL: %+v", schema.Support)
		}
	})

	t.Run("CLI --scopes csv and repeated overrides [mcp] config", func(t *testing.T) {
		names, schema := runListAndSchema(t,
			"[mcp]\nread_only = true\n",
			[]string{"--scopes", "read,location:write", "--scopes", "batch:write"},
		)
		if !slices.Contains(names, "ax_create_location") || slices.Contains(names, "ax_update_metadata") {
			t.Fatalf("unexpected tools from CLI --scopes: %v", names)
		}
		if !schema.AllowWrite || !slices.Equal(schema.Support.Scopes, []string{service.ScopeRead, service.ScopeLocationWrite, service.ScopeBatchWrite}) {
			t.Fatalf("unexpected schema from CLI --scopes: %+v", schema.Support)
		}
	})

	t.Run("CLI --read-only always wins over --scopes and config", func(t *testing.T) {
		names, schema := runListAndSchema(t,
			"[mcp]\nscopes = [\"all\"]\n",
			[]string{"--scopes", "all", "--read-only"},
		)
		if slices.Contains(names, "ax_send_message") || slices.Contains(names, "ax_create_location") {
			t.Fatalf("--read-only did not hide mutating tools: %v", names)
		}
		if !schema.ReadOnly || !slices.Equal(schema.Support.Scopes, []string{service.ScopeRead}) {
			t.Fatalf("--read-only did not force read-only schema: %+v", schema.Support)
		}
	})
}
