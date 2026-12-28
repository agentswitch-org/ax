//go:build darwin || linux

package acp

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/axdir"
	"github.com/agentswitch-org/ax/internal/broker"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/live"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/service"
	"github.com/agentswitch-org/ax/internal/testcmd"
	"github.com/google/uuid"
)

func TestMain(m *testing.M) {
	if len(os.Args) > 1 && os.Args[1] == "__ax_supervise" {
		if testcmd.RunOwned(broker.Serve) != nil {
			os.Exit(1)
		}
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func readRPCLine(t *testing.T, lines <-chan string) string {
	t.Helper()
	select {
	case line, ok := <-lines:
		if !ok {
			t.Fatal("ACP stdout closed unexpectedly")
		}
		return line
	case <-time.After(6 * time.Second):
		t.Fatal("timed out waiting for ACP response")
		return ""
	}
}

func waitFileContains(t *testing.T, path, want string) {
	t.Helper()
	deadline := time.Now().Add(4 * time.Second)
	for {
		data, err := os.ReadFile(path)
		if err == nil && strings.Contains(string(data), want) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s = %q (%v), want substring %q", path, data, err, want)
		}
		time.Sleep(15 * time.Millisecond)
	}
}

func TestEndToEndInitializedPiReadinessWhitespaceAndCancel(t *testing.T) {
	root := t.TempDir()
	for _, key := range append(config.StoreEnvironmentKeys(), "HOME", "XDG_STATE_HOME", "XDG_CONFIG_HOME", "XDG_CACHE_HOME", "XDG_RUNTIME_DIR") {
		t.Setenv(key, root)
	}
	t.Setenv("AX_CONFIG", filepath.Join(root, "config.toml"))
	t.Setenv("GORACE", "atexit_sleep_ms=0")
	testcmd.OwnSupervisors(t)

	project := filepath.Join(root, "workspace")
	otherDir := filepath.Join(root, "other")
	for _, d := range []string{project, otherDir} {
		if err := os.MkdirAll(d, 0755); err != nil {
			t.Fatal(err)
		}
	}
	link := filepath.Join(root, "workspace-link")
	if err := os.Symlink(project, link); err != nil {
		t.Fatal(err)
	}

	id := uuid.NewString()
	inputLog := filepath.Join(root, "pi.input")
	journal := filepath.Join(root, id+".jsonl")
	cfg := config.Config{
		Mux: "none",
		Harnesses: []config.Harness{{
			Name:   "pi",
			Format: "pi",
			Glob:   config.StringList{filepath.Join(root, "*.jsonl")},
			IDRe:   `/(?P<id>[^/]+)\.jsonl$`,
		}},
	}
	svc := service.New(service.Options{
		LocalOnly:  true,
		Mux:        mux.New("none"),
		LoadConfig: func() (config.Config, error) { return cfg, nil },
	})

	run, err := broker.Start(t.Context(), broker.Spec{
		ID:      id,
		Harness: "pi",
		Format:  "pi",
		Dir:     project,
		Env:     os.Environ(),
		Argv:    []string{"/bin/sh", "-c", `stty raw -echo && printf '\033[?2004hPI_READY' && exec /bin/cat >> "$1"`, "pi", inputLog},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = broker.Stop(context.Background(), id, run.RunID) })

	if err := live.StartPi(id, run.PID); err != nil {
		t.Fatal(err)
	}
	route := axdir.StatePath("pi-tui", strconv.Itoa(run.PID))
	if err := os.WriteFile(route, []byte(id+"\t"+id), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(route+".fresh", []byte(id+"\t"+run.RunID+"\t"+journal), 0600); err != nil {
		t.Fatal(err)
	}

	deadline := time.Now().Add(4 * time.Second)
	for {
		st, err := svc.ACPReadiness(t.Context(), id, run.RunID)
		if err == nil && st.PTYReady && st.HistoryReady && st.Dir != "" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("Pi readiness did not converge: %+v %v", st, err)
		}
		time.Sleep(15 * time.Millisecond)
	}

	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	lines := make(chan string, 16)
	go func() {
		defer close(lines)
		sc := bufio.NewScanner(outR)
		for sc.Scan() {
			lines <- sc.Text()
		}
	}()
	done := make(chan error, 1)
	go func() {
		done <- Serve(t.Context(), svc, id, inR, outW)
		outW.Close()
	}()
	defer func() {
		inW.Close()
		if err := <-done; err != nil {
			t.Error(err)
		}
	}()

	writeLine := func(s string) {
		t.Helper()
		if _, err := fmt.Fprintln(inW, s); err != nil {
			t.Fatal(err)
		}
	}

	// 1. Initialize advertises loadSession=true for initialized fresh Pi.
	writeLine(`{"jsonrpc":"2.0","id":0,"method":"initialize","params":{"protocolVersion":1,"clientCapabilities":{}}}`)
	initResp := readRPCLine(t, lines)
	if !strings.Contains(initResp, `"protocolVersion":1`) || !strings.Contains(initResp, `"loadSession":true`) {
		t.Fatalf("unexpected initialize response: %s", initResp)
	}

	// 2. Mismatched cwd is rejected; symlinked canonical project dir connects.
	otherJSON, _ := json.Marshal(otherDir)
	writeLine(fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"session/new","params":{"cwd":%s,"mcpServers":[]}}`, otherJSON))
	if resp := readRPCLine(t, lines); !strings.Contains(resp, `"code":-32602`) {
		t.Fatalf("expected cwd mismatch error, got %s", resp)
	}
	linkJSON, _ := json.Marshal(link)
	writeLine(fmt.Sprintf(`{"jsonrpc":"2.0","id":2,"method":"session/new","params":{"cwd":%s,"mcpServers":[]}}`, linkJSON))
	if resp := readRPCLine(t, lines); !strings.Contains(resp, `"sessionId":"`+id+`"`) {
		t.Fatalf("expected symlinked cwd to connect, got %s", resp)
	}

	// 3. Prompt with surrounding whitespace trims to match trace.go and completes cleanly.
	writeLine(promptReq("p1", id, "  hello pi  "))
	waitFileContains(t, inputLog, "\x1b[200~hello pi\x1b[201~\r")

	t1 := time.Now().UTC().Format(time.RFC3339Nano)
	t2 := time.Now().Add(10 * time.Millisecond).UTC().Format(time.RFC3339Nano)
	initialJournal := strings.Join([]string{
		fmt.Sprintf(`{"type":"session","id":%q,"cwd":%q,"timestamp":%q}`, id, project, t1),
		fmt.Sprintf(`{"type":"message","timestamp":%q,"message":{"role":"user","content":"  hello pi  "}}`, t1),
		fmt.Sprintf(`{"type":"message","timestamp":%q,"message":{"role":"assistant","stopReason":"stop","content":[{"type":"text","text":"pi reply"}]}}`, t2),
	}, "\n") + "\n"
	if err := os.WriteFile(journal, []byte(initialJournal), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(route + ".fresh"); err != nil {
		t.Fatal(err)
	}

	upd := readRPCLine(t, lines)
	if !strings.Contains(upd, `"sessionUpdate":"agent_message_chunk"`) || !strings.Contains(upd, `"text":"pi reply"`) {
		t.Fatalf("unexpected update: %s", upd)
	}
	res := readRPCLine(t, lines)
	if !strings.Contains(res, `"id":"p1"`) || !strings.Contains(res, `"stopReason":"end_turn"`) {
		t.Fatalf("unexpected prompt completion: %s", res)
	}

	// 4. Follow-up turn cancelled cleanly via real Ctrl-C and Pi stopReason=aborted.
	writeLine(promptReq("p2", id, "cancel me"))
	waitFileContains(t, inputLog, "\x1b[200~cancel me\x1b[201~\r")

	t3 := time.Now().Add(20 * time.Millisecond).UTC().Format(time.RFC3339Nano)
	appendJournal := func(line string) {
		t.Helper()
		f, err := os.OpenFile(journal, os.O_APPEND|os.O_WRONLY, 0600)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		if _, err := f.WriteString(line + "\n"); err != nil {
			t.Fatal(err)
		}
	}
	appendJournal(fmt.Sprintf(`{"type":"message","timestamp":%q,"message":{"role":"user","content":"cancel me"}}`, t3))
	// Wait briefly so the file mtime / runtime sees working state before cancel.
	time.Sleep(600 * time.Millisecond)

	writeLine(fmt.Sprintf(`{"jsonrpc":"2.0","method":"session/cancel","params":{"sessionId":%q}}`, id))
	waitFileContains(t, inputLog, "\x03")

	t4 := time.Now().Add(40 * time.Millisecond).UTC().Format(time.RFC3339Nano)
	appendJournal(fmt.Sprintf(`{"type":"message","timestamp":%q,"message":{"role":"assistant","stopReason":"aborted","errorMessage":"aborted","content":[]}}`, t4))

	cancelRes := readRPCLine(t, lines)
	if !strings.Contains(cancelRes, `"id":"p2"`) || !strings.Contains(cancelRes, `"stopReason":"cancelled"`) {
		t.Fatalf("unexpected cancel result: %s", cancelRes)
	}
}
