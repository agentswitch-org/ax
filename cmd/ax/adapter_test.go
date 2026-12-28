package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/agentswitch-org/ax/internal/adapter"
	"github.com/agentswitch-org/ax/internal/config"
)

func TestCLIAdapterHelperProcess(t *testing.T) {
	if os.Getenv("AX_CLI_ADAPTER_HELPER") != "1" {
		return
	}
	sc := bufio.NewScanner(os.Stdin)
	sc.Buffer(make([]byte, 64*1024), 4<<20)
	enc := json.NewEncoder(os.Stdout)
	for sc.Scan() {
		var req struct {
			ID     int64  `json:"id"`
			Method string `json:"method"`
		}
		if err := json.Unmarshal(sc.Bytes(), &req); err != nil {
			continue
		}
		switch req.Method {
		case adapter.MethodDescribe:
			_ = enc.Encode(map[string]any{
				"jsonrpc": "2.0", "id": req.ID,
				"result": adapter.DescribeResponse{
					ProtocolVersion: adapter.ProtocolVersion,
					Name:            "cli-fixture",
					Version:         "0.1.0",
					Kinds:           []string{adapter.KindHarness},
					Capabilities:    []adapter.Capability{adapter.CapDiscover},
				},
			})
		case adapter.MethodProbe:
			_ = enc.Encode(map[string]any{
				"jsonrpc": "2.0", "id": req.ID,
				"result": adapter.ProbeResponse{Available: true, Product: "cli-fixture", Version: "0.1.0"},
			})
		case adapter.MethodHarnessList:
			_ = enc.Encode(map[string]any{
				"jsonrpc": "2.0", "id": req.ID,
				"result": adapter.HarnessListResponse{},
			})
		default:
			_ = enc.Encode(map[string]any{
				"jsonrpc": "2.0", "id": req.ID,
				"error": map[string]any{"code": -32601, "message": fmt.Sprintf("unknown %s", req.Method)},
			})
		}
	}
	os.Exit(0)
}

func TestAdapterCLICommands(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	enabled := true
	cfg := config.Config{
		Adapters: []config.Adapter{{
			Name:      "cli-fixture",
			Kind:      adapter.KindHarness,
			Exec:      []string{exe, "-test.run=TestCLIAdapterHelperProcess"},
			Enabled:   &enabled,
			Env:       map[string]string{"AX_CLI_ADAPTER_HELPER": "1"},
			TimeoutMS: 5000,
		}},
	}

	var out, errBuf bytes.Buffer
	if code := runAdapterCommand(cfg, []string{"list"}, &out, &errBuf); code != 0 {
		t.Fatalf("adapter list failed (%d): %s", code, errBuf.String())
	}
	for _, want := range []string{"claude", "codex", "agy", "tmux", "rex", "cli-fixture"} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("adapter list output missing %q:\n%s", want, out.String())
		}
	}

	out.Reset()
	errBuf.Reset()
	if code := runAdapterCommand(cfg, []string{"list", "--json"}, &out, &errBuf); code != 0 {
		t.Fatalf("adapter list --json failed (%d): %s", code, errBuf.String())
	}
	var listed adapterListJSON
	if err := json.Unmarshal(out.Bytes(), &listed); err != nil {
		t.Fatalf("invalid list JSON: %v", err)
	}
	if len(listed.BuiltinHarnesses) < 6 || len(listed.External) != 1 {
		t.Fatalf("unexpected list JSON: %+v", listed)
	}

	out.Reset()
	errBuf.Reset()
	if code := runAdapterCommand(cfg, []string{"probe", "cli-fixture"}, &out, &errBuf); code != 0 {
		t.Fatalf("adapter probe failed (%d): stdout=%s stderr=%s", code, out.String(), errBuf.String())
	}
	if !strings.Contains(out.String(), "OK") || !strings.Contains(out.String(), "cli-fixture") {
		t.Fatalf("unexpected probe output: %s", out.String())
	}

	t.Setenv("AX_CLI_ADAPTER_HELPER", "1")
	out.Reset()
	errBuf.Reset()
	if code := runAdapterCommand(cfg, []string{"check", "--", exe, "-test.run=TestCLIAdapterHelperProcess"}, &out, &errBuf); code != 0 {
		t.Fatalf("adapter check failed (%d): stdout=%s stderr=%s", code, out.String(), errBuf.String())
	}
	if !strings.Contains(out.String(), "PASS describe") || !strings.Contains(out.String(), "PASS harness/list") {
		t.Fatalf("unexpected check output: %s", out.String())
	}
}
