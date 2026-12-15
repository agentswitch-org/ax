package app

import (
	"bufio"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	"unicode/utf16"

	"github.com/agentswitch-org/ax/internal/adapter"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/finder"
	"github.com/agentswitch-org/ax/internal/harness"
	"github.com/agentswitch-org/ax/internal/session"
)

func TestAppExternalHarnessHelperProcess(t *testing.T) {
	if os.Getenv("AX_APP_EXT_HARNESS_HELPER") != "1" {
		return
	}
	sc := bufio.NewScanner(os.Stdin)
	sc.Buffer(make([]byte, 64*1024), 4<<20)
	enc := json.NewEncoder(os.Stdout)
	for sc.Scan() {
		var req struct {
			ID     int64           `json:"id"`
			Method string          `json:"method"`
			Params json.RawMessage `json:"params"`
		}
		if err := json.Unmarshal(sc.Bytes(), &req); err != nil {
			continue
		}
		switch req.Method {
		case adapter.MethodDescribe:
			caps := []adapter.Capability{adapter.CapLaunch, adapter.CapResume, adapter.CapPermissionMode}
			if os.Getenv("AX_INDEX_ONLY") == "1" {
				caps = []adapter.Capability{adapter.CapDiscover}
			}
			_ = enc.Encode(map[string]any{
				"jsonrpc": "2.0", "id": req.ID,
				"result": adapter.DescribeResponse{
					ProtocolVersion: adapter.ProtocolVersion,
					Name:            "appext",
					Version:         "1.0.0",
					Kinds:           []string{adapter.KindHarness},
					Capabilities:    caps,
				},
			})
		case adapter.MethodProbe:
			_ = enc.Encode(map[string]any{
				"jsonrpc": "2.0", "id": req.ID,
				"result": adapter.ProbeResponse{Available: true, Product: "appext", Version: "1.0.0"},
			})
		case adapter.MethodHarnessPlanLaunch:
			var p adapter.PlanLaunchRequest
			_ = json.Unmarshal(req.Params, &p)
			argv := append([]string{"appext-cli", "new"}, p.Args...)
			_ = enc.Encode(map[string]any{
				"jsonrpc": "2.0", "id": req.ID,
				"result": adapter.LaunchPlan{
					Argv: argv,
					Env:  map[string]string{"APPEXT_LAUNCH": "1"},
					Dir:  p.Dir,
				},
			})
		case adapter.MethodHarnessPlanResume:
			var p adapter.PlanResumeRequest
			_ = json.Unmarshal(req.Params, &p)
			argv := append([]string{"appext-cli", "resume", p.ID}, p.Args...)
			_ = enc.Encode(map[string]any{
				"jsonrpc": "2.0", "id": req.ID,
				"result": adapter.LaunchPlan{
					Argv: argv,
					Env:  map[string]string{"APPEXT_RESUME": "1"},
					Dir:  p.Dir,
				},
			})
		case adapter.MethodHarnessSetPermissionMode:
			var p adapter.SetPermissionModeRequest
			_ = json.Unmarshal(req.Params, &p)
			_ = enc.Encode(map[string]any{
				"jsonrpc": "2.0", "id": req.ID,
				"result": adapter.SetPermissionModeResponse{
					Applied: p.Mode == "on" || p.Mode == "off",
				},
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

func TestExternalHarnessLaunchResumeAndPermissions(t *testing.T) {
	t.Cleanup(func() {
		adapter.CloseAll()
		harness.ClearConfiguredAdapters()
	})
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	enabled := true
	extAdapter := config.Adapter{
		Name:      "appext",
		Kind:      adapter.KindHarness,
		Exec:      []string{exe, "-test.run=TestAppExternalHarnessHelperProcess"},
		Enabled:   &enabled,
		Env:       map[string]string{"AX_APP_EXT_HARNESS_HELPER": "1"},
		TimeoutMS: 5000,
	}
	harness.SetConfiguredAdapters([]config.Adapter{extAdapter})

	h := config.Harness{Name: "appext", Format: "adapter:appext"}
	dir := t.TempDir()
	s := session.Session{
		Details: session.Details{ID: "sess-ext-1", Harness: "appext", Dir: dir},
		Format:  "adapter:appext",
	}

	lp, err := launchPlan(h, dir, "new-1", "--fast")
	if err != nil {
		t.Fatalf("launchPlan: %v", err)
	}
	if !slices.Equal(lp.Argv, []string{"appext-cli", "new", "--fast"}) || !slices.Contains(lp.Env, "APPEXT_LAUNCH=1") {
		t.Fatalf("unexpected launchPlan: %+v", lp)
	}
	if cmd := launchCmd(h, nil, "new-1", dir); !strings.Contains(cmd, "appext-cli") || !strings.Contains(cmd, "APPEXT_LAUNCH") {
		t.Fatalf("unexpected launchCmd: %q", cmd)
	}

	override := "--verbose"
	rp, err := resumePlan(h, s, &override)
	if err != nil {
		t.Fatalf("resumePlan: %v", err)
	}
	if !slices.Equal(rp.Argv, []string{"appext-cli", "resume", "sess-ext-1", "--verbose"}) || !slices.Contains(rp.Env, "APPEXT_RESUME=1") {
		t.Fatalf("unexpected resumePlan: %+v", rp)
	}
	if cmd := resumeCmd(h, s, &override); !strings.Contains(cmd, "appext-cli") || !strings.Contains(cmd, "sess-ext-1") {
		t.Fatalf("unexpected resumeCmd: %q", cmd)
	}

	cfg := config.Config{
		Harnesses: []config.Harness{h},
		Adapters:  []config.Adapter{extAdapter},
	}
	a := App{}
	if err := a.changePermissions(finder.Choice{
		Config:      cfg,
		Picked:      []session.Session{s},
		Permissions: "on",
	}); err != nil {
		t.Fatalf("changePermissions native external toggle failed: %v", err)
	}
}

func TestIndexOnlyAdapterLegacyTemplates(t *testing.T) {
	t.Cleanup(func() { adapter.CloseAll(); harness.ClearConfiguredAdapters() })
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	harness.SetConfiguredAdapters([]config.Adapter{{
		Name: "appext", Kind: adapter.KindHarness,
		Exec: []string{exe, "-test.run=TestAppExternalHarnessHelperProcess"},
		Env:  map[string]string{"AX_APP_EXT_HARNESS_HELPER": "1", "AX_INDEX_ONLY": "1"},
	}})
	h := config.Harness{Name: "appext", Format: "adapter:appext", Launch: "legacy start {newid} {args}", Resume: "legacy resume {id} {args}"}
	s := session.Session{Details: session.Details{ID: "saved", Harness: h.Name, Dir: t.TempDir()}}
	args := "--fast"
	lp, err := launchPlan(h, s.Dir, "new-id", args)
	if err != nil {
		t.Fatal(err)
	}
	rp, err := resumePlan(h, s, &args)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ cmd, id string }{
		{decodeEncodedPowerShell(strings.Join(lp.Argv, " ")), "new-id"},
		{decodeEncodedPowerShell(strings.Join(rp.Argv, " ")), "saved"},
		{decodeEncodedPowerShell(launchCmd(h, &args, "new-id", s.Dir)), "new-id"},
		{decodeEncodedPowerShell(resumeCmd(h, s, &args)), "saved"},
	} {
		if !strings.Contains(tc.cmd, "legacy") || !strings.Contains(tc.cmd, tc.id) || strings.Count(tc.cmd, args) != 1 {
			t.Fatalf("bad template fallback %q", tc.cmd)
		}
	}
}

func decodeEncodedPowerShell(cmd string) string {
	idx := strings.Index(cmd, "-EncodedCommand")
	if idx < 0 {
		return cmd
	}
	rest := strings.TrimLeft(cmd[idx+len("-EncodedCommand"):], "'\" \t")
	if i := strings.IndexAny(rest, "'\" \t"); i >= 0 {
		rest = rest[:i]
	}
	raw, err := base64.StdEncoding.DecodeString(rest)
	if err != nil || len(raw)%2 != 0 {
		return cmd
	}
	u16 := make([]uint16, len(raw)/2)
	for i := range u16 {
		u16[i] = binary.LittleEndian.Uint16(raw[i*2:])
	}
	return string(utf16.Decode(u16))
}

func TestDecodeEncodedPowerShellQuotedAndUnquoted(t *testing.T) {
	const b64 = "bABlAGcAYQBjAHkAIABzAHQAYQByAHQAIAAnAG4AZQB3AC0AaQBkACcAIAAtAC0AZgBhAHMAdAA="
	const want = "legacy start 'new-id' --fast"
	for _, cmd := range []string{
		`pwsh.exe -NoProfile -EncodedCommand ` + b64,
		`cd 'C:\Temp\dir' && & 'C:\Program Files\PowerShell\7\pwsh.exe' '-NoProfile' '-EncodedCommand' '` + b64 + `'`,
	} {
		if got := decodeEncodedPowerShell(cmd); got != want {
			t.Fatalf("decodeEncodedPowerShell(%q) = %q, want %q", cmd, got, want)
		}
	}
}
