package acp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/agentswitch-org/ax/internal/peerlink"
	"github.com/agentswitch-org/ax/internal/service"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/state"
)

type recordedOp struct {
	id, run        string
	text           string
	interrupt      bool
	expectInputSeq uint64
}

// Script the AX observations independently of the ACP pipe, including owner
// switches, readiness state, and journal writes between polls. Virtual time
// drives deadlines deterministically.
type fixture struct {
	mu           sync.Mutex
	view         service.SessionInspection
	ready        service.ACPReadiness
	readyErr     error
	rows         []session.Turn
	ops          []recordedOp
	sendErr      error
	interruptErr error
	resetAfter   string
	historyErr   error
	reads        int
	in           *io.PipeWriter
	out          bytes.Buffer
	done         chan error
	dir          string
}

// synctest.Wait lets the driver observe completed polls. Virtual time alone
// does not publish driver edits or buffer resets to the next timer-driven poll.
func (f *fixture) Write(p []byte) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.out.Write(p)
}

func (f *fixture) output() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.out.String()
}

func (f *fixture) sent() []recordedOp {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.ops)
}

func (f *fixture) readCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.reads
}

func (f *fixture) Inspect(context.Context, string, service.InspectOptions) (service.SessionInspection, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.view, nil
}

func (f *fixture) ACPReadiness(_ context.Context, id, run string) (service.ACPReadiness, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.readyErr != nil {
		return service.ACPReadiness{}, f.readyErr
	}
	if id != f.view.ID || (run != "" && run != f.view.RunID) {
		return service.ACPReadiness{}, service.ErrManagedChanged
	}
	r := f.ready
	r.RunID = f.view.RunID
	return r, nil
}

func (f *fixture) SendACPReady(_ context.Context, id, run, text string, expectInputSeq uint64) (uint64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.ops = append(f.ops, recordedOp{id: id, run: run, text: text, expectInputSeq: expectInputSeq})
	if f.sendErr != nil {
		return 0, f.sendErr
	}
	if id != f.view.ID || run != f.view.RunID {
		return 0, service.ErrRunChanged
	}
	if f.ready.InputSeq != expectInputSeq || !f.ready.PTYReady || f.ready.UnsubmittedDraft || (f.ready.FeedPhase != "" && f.ready.FeedPhase != "idle") {
		return 0, service.ErrNotReady
	}
	f.ready.InputSeq++
	f.ready.LastInputAt = time.Now()
	return f.ready.InputSeq, nil
}

func (f *fixture) InterruptACPReady(_ context.Context, id, run string, expectInputSeq uint64) (uint64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.ops = append(f.ops, recordedOp{id: id, run: run, interrupt: true, expectInputSeq: expectInputSeq})
	if f.interruptErr != nil {
		return 0, f.interruptErr
	}
	if id != f.view.ID || run != f.view.RunID {
		return 0, service.ErrRunChanged
	}
	if f.ready.InputSeq != expectInputSeq || !f.ready.PTYReady {
		return 0, service.ErrNotReady
	}
	f.ready.InputSeq++
	f.ready.LastInputAt = time.Now()
	return f.ready.InputSeq, nil
}

func (f *fixture) ReadHistoryPage(_ context.Context, id, after string, limit int) (peerlink.HistoryPage, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reads++
	if f.historyErr != nil {
		return peerlink.HistoryPage{}, f.historyErr
	}
	i, err := strconv.Atoi(after)
	if err != nil || i > len(f.rows) || after == f.resetAfter {
		return peerlink.HistoryPage{SessionID: id, Reset: true}, nil
	}
	end := min(len(f.rows), i+limit)
	return peerlink.HistoryPage{SessionID: id, Turns: slices.Clone(f.rows[i:end]), Cursor: strconv.Itoa(end), More: end != len(f.rows)}, nil
}

const (
	initRequest = `{"jsonrpc":"2.0","id":0,"method":"initialize","params":{"protocolVersion":1,"clientCapabilities":{}}}`
	askRequest  = `{"jsonrpc":"2.0","id":"p","method":"session/prompt","params":{"sessionId":"s","prompt":[{"type":"text","text":"alpha"}]}}`
	cancelNote  = `{"jsonrpc":"2.0","method":"session/cancel","params":{"sessionId":"s"}}`
)

func (f *fixture) newReq(cwd string) string {
	b, _ := json.Marshal(cwd)
	return fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"session/new","params":{"cwd":%s,"mcpServers":[]}}`, b)
}

func (f *fixture) loadReq(id, cwd string) string {
	bID, _ := json.Marshal(id)
	bCwd, _ := json.Marshal(cwd)
	return fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"session/load","params":{"sessionId":%s,"cwd":%s,"mcpServers":[]}}`, bID, bCwd)
}

func promptReq(reqID, sessionID, text string) string {
	bReq, _ := json.Marshal(reqID)
	bSess, _ := json.Marshal(sessionID)
	bText, _ := json.Marshal(text)
	return fmt.Sprintf(`{"jsonrpc":"2.0","id":%s,"method":"session/prompt","params":{"sessionId":%s,"prompt":[{"type":"text","text":%s}]}}`, bReq, bSess, bText)
}

func rawClient(t *testing.T, setup func(*testing.T, *fixture), test func(*testing.T, *fixture)) {
	t.Helper()
	projectDir := t.TempDir()
	synctest.Test(t, func(t *testing.T) {
		in, w := io.Pipe()
		f := &fixture{
			in:   w,
			done: make(chan error, 1),
			dir:  projectDir,
			view: service.SessionInspection{
				ID: "s", RunID: "run", Managed: true, State: state.Live,
				Capabilities: service.SessionCapabilities{Send: true, Interrupt: true, Turns: true, HistoryPages: true},
			},
			ready: service.ACPReadiness{
				RunID:          "run",
				Dir:            projectDir,
				Runtime:        state.Runtime{Activity: state.Idle},
				PTYReady:       true,
				RawMode:        true,
				ForegroundOK:   true,
				BracketedPaste: true,
				HasOutput:      true,
				HistoryReady:   true,
			},
		}
		if setup != nil {
			setup(t, f)
		}
		go func() { f.done <- Serve(t.Context(), f, "s", in, f) }()
		defer func() {
			w.Close()
			if err := <-f.done; err != nil {
				t.Error(err)
			}
		}()
		test(t, f)
	})
}

func client(t *testing.T, test func(*testing.T, *fixture)) {
	t.Helper()
	rawClient(t, nil, func(t *testing.T, f *fixture) {
		f.send(t, initRequest)
		f.expect(t, `"protocolVersion":1`, `"loadSession":true`)
		test(t, f)
	})
}

func (f *fixture) send(t *testing.T, request string) {
	t.Helper()
	if _, err := fmt.Fprintln(f.in, request); err != nil {
		t.Fatal(err)
	}
	synctest.Wait()
}

func (f *fixture) expect(t *testing.T, parts ...string) string {
	t.Helper()
	synctest.Wait()
	f.mu.Lock()
	out := f.out.String()
	f.out.Reset()
	f.mu.Unlock()
	if len(parts) == 0 && out != "" {
		t.Fatalf("unexpected response: %s", out)
	}
	for _, part := range parts {
		if !strings.Contains(out, part) {
			t.Fatalf("missing %q in %s", part, out)
		}
	}
	for line := range strings.Lines(out) {
		if !json.Valid([]byte(line)) || !strings.Contains(line, `"jsonrpc":"2.0"`) {
			t.Fatalf("non-RPC stdout: %s", line)
		}
	}
	return out
}

func (f *fixture) start(t *testing.T) {
	t.Helper()
	f.send(t, f.newReq(f.dir))
	f.expect(t, `"sessionId":"s"`)
	f.send(t, askRequest)
	if ops := f.sent(); len(ops) != 1 || ops[0] != (recordedOp{id: "s", run: "run", text: "alpha", expectInputSeq: 0}) {
		t.Fatalf("unbound or duplicate send: %+v", ops)
	}
}

func (f *fixture) add(role, text string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.rows = append(f.rows, session.Turn{Role: role, Text: text, Time: time.Now()})
}

func (f *fixture) setRuntime(rt state.Runtime) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.ready.Runtime = rt
}

func (f *fixture) stop() {
	now := time.Now()
	f.setRuntime(state.Runtime{Activity: state.Idle, StoppedAt: now, SignalAt: now})
}

func TestLoadCompleteOrNothing(t *testing.T) {
	for _, reset := range []bool{false, true} {
		t.Run(fmt.Sprint(reset), func(t *testing.T) {
			client(t, func(t *testing.T, f *fixture) {
				f.add("user", "old prompt")
				for range 750 {
					f.add("trace", "private tool data")
				}
				f.add("screen", "screen noise")
				f.add("error", "old error")
				f.add("assistant", "old answer")
				if reset {
					f.mu.Lock()
					f.resetAfter = "500"
					f.mu.Unlock()
				}
				f.send(t, f.loadReq("s", f.dir))
				out := f.output()
				if reset {
					if strings.Contains(out, "session/update") {
						t.Fatal("partial replay before validating cursor", out)
					}
					f.expect(t, `"error"`)
					return
				}
				if strings.Count(out, "session/update") != 2 || strings.Index(out, "old prompt") > strings.Index(out, "old answer") || strings.Index(out, "old answer") > strings.Index(out, `"result"`) {
					t.Fatal(out)
				}
				f.expect(t, "user_message_chunk", "agent_message_chunk", "old prompt", "old answer", `"result":{}`)
			})
		})
	}
}

func TestLoadSessionAdvertisement(t *testing.T) {
	cases := []struct {
		name  string
		setup func(*testing.T, *fixture)
		want  bool
	}{
		{"supported", nil, true},
		{"no history pages capability", func(_ *testing.T, f *fixture) { f.view.Capabilities.HistoryPages = false }, false},
		{"history not ready", func(_ *testing.T, f *fixture) { f.ready.HistoryReady = false }, false},
		{"history read error", func(_ *testing.T, f *fixture) { f.historyErr = errors.New("broken journal") }, false},
		{"history reset", func(_ *testing.T, f *fixture) { f.resetAfter = "0" }, false},
		{"stale session", func(_ *testing.T, f *fixture) { f.view.State = state.Crash }, false},
		{"unverified dir", func(_ *testing.T, f *fixture) { f.ready.Dir = "" }, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rawClient(t, tc.setup, func(t *testing.T, f *fixture) {
				f.send(t, initRequest)
				f.expect(t, `"protocolVersion":1`, fmt.Sprintf(`"loadSession":%t`, tc.want))
				if !tc.want {
					f.send(t, f.loadReq("s", f.dir))
					f.expect(t, `"code":-32601`, "session/load is not supported")
				}
			})
		})
	}
}

func TestProjectDirectoryValidation(t *testing.T) {
	t.Run("symlink and trailing slash match canonical project dir", func(t *testing.T) {
		parent := t.TempDir()
		link := filepath.Join(parent, "proj-link")
		rawClient(t, func(t *testing.T, f *fixture) {
			if err := os.Symlink(f.dir, link); err != nil {
				t.Fatal(err)
			}
		}, func(t *testing.T, f *fixture) {
			f.send(t, initRequest)
			f.expect(t, `"loadSession":true`)
			f.send(t, f.newReq(link+string(os.PathSeparator)))
			f.expect(t, `"sessionId":"s"`)
		})
	})

	t.Run("rejects mismatched subdir parent relative nonexistent and file cwds", func(t *testing.T) {
		otherDir := t.TempDir()
		client(t, func(t *testing.T, f *fixture) {
			subDir := filepath.Join(f.dir, "sub")
			if err := os.MkdirAll(subDir, 0755); err != nil {
				t.Fatal(err)
			}
			filePath := filepath.Join(f.dir, "file.txt")
			if err := os.WriteFile(filePath, []byte("x"), 0600); err != nil {
				t.Fatal(err)
			}
			parentDir := filepath.Dir(f.dir)
			missingDir := filepath.Join(f.dir, "does-not-exist")
			for _, bad := range []string{otherDir, subDir, parentDir, "relative/path", missingDir, filePath} {
				f.send(t, f.newReq(bad))
				f.expect(t, `"code":-32602`)
			}
			// Mismatched cwd is non-fatal; matching canonical dir still connects.
			f.send(t, f.newReq(f.dir))
			f.expect(t, `"sessionId":"s"`)
		})
	})

	t.Run("fails closed if active session dir is unverified or changes", func(t *testing.T) {
		rawClient(t, func(_ *testing.T, f *fixture) { f.ready.Dir = "" }, func(t *testing.T, f *fixture) {
			f.send(t, initRequest)
			f.expect(t, `"loadSession":false`)
			f.send(t, f.newReq(f.dir))
			f.expect(t, `"code":-32000`, "project directory")
		})
		otherDir := t.TempDir()
		client(t, func(t *testing.T, f *fixture) {
			f.send(t, f.newReq(f.dir))
			f.expect(t, `"sessionId":"s"`)
			f.mu.Lock()
			f.ready.Dir = otherDir
			f.mu.Unlock()
			f.send(t, askRequest)
			f.expect(t, `"code":-32000`, "project directory changed")
			if len(f.sent()) != 0 {
				t.Fatalf("wrote prompt after project dir changed: %+v", f.sent())
			}
		})
	})
}

func TestRejectUnsupportedSetupAndPromptOverrides(t *testing.T) {
	t.Run("initialize strict validation", func(t *testing.T) {
		badInits := []string{
			`{"jsonrpc":"2.0","id":0,"method":"initialize","params":{"protocolVersion":1,"extra":true}}`,
			`{"jsonrpc":"2.0","id":0,"method":"initialize","params":{"protocolVersion":1,"_meta":{"override":1}}}`,
			`{"jsonrpc":"2.0","id":0,"method":"initialize","params":{"protocolVersion":1,"protocolVersion":1}}`,
			`{"jsonrpc":"2.0","id":0,"method":"initialize","params":{"protocolVersion":1.5}}`,
			`{"jsonrpc":"2.0","id":0,"method":"initialize","params":{"protocolVersion":1,"clientCapabilities":[]}}`,
			`{"jsonrpc":"2.0","id":0,"method":"initialize","params":{"protocolVersion":1,"clientInfo":"zed"}}`,
		}
		for _, req := range badInits {
			rawClient(t, nil, func(t *testing.T, f *fixture) {
				f.send(t, req)
				f.expect(t, `"code":-32602`)
			})
		}
		rawClient(t, nil, func(t *testing.T, f *fixture) {
			f.send(t, `{"jsonrpc":"2.0","id":0,"method":"initialize","params":{"protocolVersion":1,"clientCapabilities":{"fs":{"readTextFile":true}},"clientInfo":{"name":"acpx","version":"1.0"},"_meta":{}}}`)
			f.expect(t, `"protocolVersion":1`, `"loadSession":true`)
		})
	})

	t.Run("session setup and prompt overrides rejected", func(t *testing.T) {
		client(t, func(t *testing.T, f *fixture) {
			cwdJSON, _ := json.Marshal(f.dir)
			badSetups := []string{
				askRequest,
				f.loadReq("other", f.dir),
				fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"session/new","params":{"cwd":%s,"mcpServers":[{"command":"do-not-run"}]}}`, cwdJSON),
				fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"session/new","params":{"cwd":%s,"mcpServers":null}}`, cwdJSON),
				fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"session/new","params":{"cwd":%s,"mcpServers":{}}}`, cwdJSON),
				fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"session/new","params":{"cwd":%s,"mcpServers":[{"command":"x"}],"mcpServers":[]}}`, cwdJSON),
				fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"session/new","params":{"cwd":%s,"mcpServers":[],"model":"gpt-5"}}`, cwdJSON),
				fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"session/new","params":{"cwd":%s,"mcpServers":[],"mode":"plan"}}`, cwdJSON),
				fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"session/new","params":{"cwd":%s,"mcpServers":[],"systemPrompt":"override"}}`, cwdJSON),
				fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"session/new","params":{"cwd":%s,"mcpServers":[],"_meta":{"k":"v"}}}`, cwdJSON),
				fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"session/new","params":{"cwd":%s,"sessionId":"s","mcpServers":[]}}`, cwdJSON),
				fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"session/new","params":{"CWD":%s,"mcpServers":[]}}`, cwdJSON),
			}
			for _, bad := range badSetups {
				f.send(t, bad)
				f.expect(t, `"code":-32602`)
			}

			f.send(t, f.newReq(f.dir))
			f.expect(t, `"sessionId":"s"`)

			badPrompts := []string{
				`{"jsonrpc":"2.0","id":"p1","method":"session/prompt","params":{"sessionId":"s","prompt":[{"type":"text","text":"hi"}],"model":"other"}}`,
				`{"jsonrpc":"2.0","id":"p2","method":"session/prompt","params":{"sessionId":"s","prompt":[{"type":"text","text":"hi"}],"mode":"yolo"}}`,
				`{"jsonrpc":"2.0","id":"p3","method":"session/prompt","params":{"sessionId":"s","prompt":[{"type":"text","text":"hi"}],"systemPrompt":"override"}}`,
				`{"jsonrpc":"2.0","id":"p4","method":"session/prompt","params":{"sessionId":"s","prompt":[{"type":"text","text":"hi"}],"_meta":{"k":1}}}`,
				`{"jsonrpc":"2.0","id":"p5","method":"session/prompt","params":{"sessionId":"s","prompt":[{"type":"text","text":"hi"},{"type":"text","text":"there"}]}}`,
				`{"jsonrpc":"2.0","id":"p6","method":"session/prompt","params":{"sessionId":"s","prompt":[{"type":"image","data":"abc"}]}}`,
				`{"jsonrpc":"2.0","id":"p7","method":"session/prompt","params":{"sessionId":"s","prompt":[{"type":"text","text":"hi","annotations":{"priority":1}}]}}`,
				`{"jsonrpc":"2.0","id":"p8","method":"session/prompt","params":{"sessionId":"s","prompt":[{"type":"text","text":"hi","_meta":{"x":1}}]}}`,
				`{"jsonrpc":"2.0","id":"p9","method":"session/prompt","params":{"sessionId":"s","prompt":null}}`,
				`{"jsonrpc":"2.0","id":"p10","method":"session/prompt","params":{"SessionID":"s","prompt":[{"type":"text","text":"hi"}]}}`,
				`{"jsonrpc":"2.0","id":"p11","method":"session/prompt","params":{"sessionId":"other","prompt":[{"type":"text","text":"hi"}]}}`,
			}
			for _, bad := range badPrompts {
				f.send(t, bad)
				f.expect(t, `"code":-32602`)
			}
			if len(f.sent()) != 0 {
				t.Fatalf("unsupported setup/override reached PTY: %+v", f.sent())
			}
		})
	})
}

func TestPromptWhitespaceAndSyntaxGuards(t *testing.T) {
	client(t, func(t *testing.T, f *fixture) {
		f.send(t, f.newReq(f.dir))
		f.expect(t, `"sessionId":"s"`)

		rejected := []string{
			"",
			"   ",
			"/reset",
			"  /reset  ",
			"!rm",
			"  !rm  ",
			"line1\nline2",
			"\nalpha",
			"alpha\n",
			"a\rb",
			"a\tb",
			"a\u2028b",
			"a\u2029b",
			"a\u200bb",
			"bad\x03",
			"bad\x1b",
			"alpha\\",
			"  alpha\\  ",
			strings.Repeat("x", service.MaxDraftBytes+1),
		}
		for i, bad := range rejected {
			f.send(t, promptReq(fmt.Sprintf("bad-%d", i), "s", bad))
			f.expect(t, `"code":-32602`)
		}
		if len(f.sent()) != 0 {
			t.Fatalf("rejected syntax reached PTY: %+v", f.sent())
		}

		// Leading/trailing non-control spaces are trimmed before sending so
		// trace-trimmed echoes match exactly without false conflicts.
		f.send(t, promptReq("ws", "s", "  alpha   beta  "))
		ops := f.sent()
		if len(ops) != 1 || ops[0].text != "alpha   beta" {
			t.Fatalf("expected trimmed prompt sent, got %+v", ops)
		}
		f.add("user", "alpha   beta")
		f.add("assistant", "ok")
		f.stop()
		time.Sleep(time.Second)
		f.expect(t, `"id":"ws"`, `"text":"ok"`, `"stopReason":"end_turn"`)
	})
}

func TestPreSendReadinessGuards(t *testing.T) {
	client(t, func(t *testing.T, f *fixture) {
		f.send(t, f.newReq(f.dir))
		f.expect(t, `"sessionId":"s"`)

		// Idle runtime activity alone does not prove PTY readiness.
		f.mu.Lock()
		f.ready.PTYReady = false
		f.ready.Runtime = state.Runtime{Activity: state.Idle}
		f.mu.Unlock()
		f.send(t, askRequest)
		f.expect(t, `"code":-32000`, "PTY is not ready")

		// Existing draft blocks send.
		f.mu.Lock()
		f.ready.PTYReady = true
		f.ready.UnsubmittedDraft = true
		f.mu.Unlock()
		f.send(t, askRequest)
		f.expect(t, `"code":-32000`, "existing draft")

		// Busy live feed blocks send.
		f.mu.Lock()
		f.ready.UnsubmittedDraft = false
		f.ready.FeedPhase = "working"
		f.mu.Unlock()
		f.send(t, askRequest)
		f.expect(t, `"code":-32000`, "not idle")

		// Uncompleted external concurrent input blocks send.
		f.mu.Lock()
		f.ready.FeedPhase = "idle"
		f.ready.InputSeq = 4
		f.ready.LastInputAt = time.Now()
		f.mu.Unlock()
		f.send(t, askRequest)
		f.expect(t, `"code":-32000`, "concurrent input")

		// Native waiting blocks send.
		f.mu.Lock()
		f.ready.LastInputAt = time.Time{}
		f.ready.Runtime.Waiting = "input"
		f.mu.Unlock()
		f.send(t, askRequest)
		f.expect(t, `"code":-32000`, "native input")

		if len(f.sent()) != 0 {
			t.Fatalf("blocked prompts still attempted PTY send: %+v", f.sent())
		}

		// Atomic ErrNotReady from broker/service is non-fatal and retryable.
		f.mu.Lock()
		f.ready.Runtime.Waiting = ""
		f.sendErr = service.ErrNotReady
		f.mu.Unlock()
		f.send(t, askRequest)
		f.expect(t, `"code":-32000`, "not ready")

		// Once ready and clear, retry succeeds on the same open connection.
		f.mu.Lock()
		f.sendErr = nil
		f.mu.Unlock()
		f.send(t, promptReq("ok", "s", "alpha"))
		f.add("user", "alpha")
		f.add("assistant", "done")
		f.stop()
		time.Sleep(time.Second)
		f.expect(t, `"id":"ok"`, `"stopReason":"end_turn"`)
	})
}

func TestBusyFeedPhaseBlocksPast30Seconds(t *testing.T) {
	client(t, func(t *testing.T, f *fixture) {
		f.send(t, f.newReq(f.dir))
		f.expect(t, `"sessionId":"s"`)

		// A lifecycle busy phase persists past 30s without heartbeats and must
		// keep blocking submit even when runtime activity looks idle.
		for _, phase := range []string{"working", "tool", "waiting", "error"} {
			f.mu.Lock()
			f.ready.Runtime = state.Runtime{Activity: state.Idle}
			f.ready.FeedPhase = phase
			f.mu.Unlock()
			time.Sleep(31 * time.Second)
			f.send(t, promptReq("busy-"+phase, "s", "alpha"))
			f.expect(t, `"code":-32000`)
		}
		if len(f.sent()) != 0 {
			t.Fatalf("busy feed >30s allowed prompt send: %+v", f.sent())
		}

		// Once an idle lifecycle signal arrives, submit succeeds; if the feed
		// stays busy ("tool") for >30s during a turn, completion never fires early.
		f.mu.Lock()
		f.ready.FeedPhase = "idle"
		f.mu.Unlock()
		f.send(t, promptReq("long-tool", "s", "alpha"))
		f.add("user", "alpha")
		f.add("assistant", "still running tool")
		f.mu.Lock()
		f.ready.FeedPhase = "tool"
		f.ready.Runtime = state.Runtime{Activity: state.Working, SignalAt: time.Now()}
		f.mu.Unlock()
		time.Sleep(31 * time.Second)
		f.expect(t, `"text":"still running tool"`)
		// Even with an idle runtime snapshot while FeedPhase is still "tool",
		// completion waits for the explicit idle lifecycle transition.
		f.stop()
		time.Sleep(2 * time.Second)
		f.expect(t)

		f.mu.Lock()
		f.ready.FeedPhase = "idle"
		f.mu.Unlock()
		time.Sleep(time.Second)
		f.expect(t, `"id":"long-tool"`, `"stopReason":"end_turn"`)
	})
}

func TestFirstPromptWorkingHistoryAndDelayedStop(t *testing.T) {
	client(t, func(t *testing.T, f *fixture) {
		f.stop() // previous turn's terminal marker must not end this one
		f.start(t)
		time.Sleep(time.Second) // Pi has not saved any journal yet
		f.expect(t)
		f.add("assistant", "unrelated before echo")
		f.add("screen", "terminal")
		time.Sleep(time.Second)
		f.expect(t)
		f.add("user", "alpha")
		f.add("assistant", "progress")
		for range 725 {
			f.add("trace", "not an answer")
		}
		rt := state.Runtime{Activity: state.Working, SignalAt: time.Now()}
		f.setRuntime(rt)
		time.Sleep(time.Second)
		synctest.Wait()
		if out := f.output(); strings.Count(out, "session/update") != 1 {
			t.Fatal(out)
		}
		f.expect(t, `"text":"progress"`)
		rt.Activity = state.Idle
		f.setRuntime(rt)
		time.Sleep(4 * time.Second)
		f.expect(t)
		rt.Activity = state.Working
		f.setRuntime(rt)
		f.add("assistant", "final answer")
		time.Sleep(time.Second)
		f.expect(t, `"text":"final answer"`)
		f.stop()
		time.Sleep(time.Second)
		synctest.Wait()
		if strings.Contains(f.output(), "session/update") {
			t.Fatal("duplicated working text")
		}
		f.expect(t, `"id":"p"`, `"stopReason":"end_turn"`)
		f.send(t, strings.Replace(askRequest, `"p"`, `"next"`, 1))
		time.Sleep(2 * time.Second)
		f.expect(t)
		f.add("user", "alpha")
		f.add("assistant", "next answer")
		f.stop()
		time.Sleep(time.Second)
		synctest.Wait()
		if strings.Contains(f.output(), "final answer") || len(f.sent()) != 2 {
			t.Fatal("stale cursor or duplicate delivery")
		}
		f.expect(t, `"id":"next"`, "next answer", "end_turn")
	})
}

func TestCloseOnUncertainty(t *testing.T) {
	for _, scenario := range []string{"delivery", "no echo", "other user", "error", "reset", "stale run", "rewritten", "terminal without answer"} {
		t.Run(scenario, func(t *testing.T) {
			client(t, func(t *testing.T, f *fixture) {
				if scenario == "delivery" {
					f.mu.Lock()
					f.sendErr = errors.New("possibly submitted")
					f.mu.Unlock()
				}
				f.start(t)
				switch scenario {
				case "no echo":
					f.add("assistant", "noise")
				case "other user":
					f.add("user", "alpha")
					f.add("user", "different")
					f.add("assistant", "foreign answer")
				case "error":
					f.add("user", "alpha")
					f.add("error", "quota")
				case "reset":
					f.mu.Lock()
					f.resetAfter = "0"
					f.mu.Unlock()
				case "stale run":
					f.mu.Lock()
					f.view.RunID = "replacement"
					f.mu.Unlock()
				case "rewritten":
					f.add("user", "alpha")
					f.add("assistant", "progress")
					time.Sleep(time.Second)
					f.expect(t, "progress")
					f.mu.Lock()
					f.rows[1].Text = "changed"
					f.mu.Unlock()
				case "terminal without answer":
					f.add("user", "alpha")
					f.stop()
				}
				time.Sleep(31 * time.Second)
				synctest.Wait()
				if out := f.output(); strings.Contains(out, "session/update") || strings.Contains(out, "stopReason") || len(f.sent()) != 1 {
					t.Fatal(out, f.sent())
				}
				f.expect(t, `"error"`, `"id":"p"`)
				if _, err := fmt.Fprintln(f.in, askRequest); err == nil {
					t.Fatal("accepted a replay on an ambiguous connection")
				}
			})
		})
	}
}

func TestCancelSemanticsAndEdgeCases(t *testing.T) {
	t.Run("confirmed cancel waits for fresh stop stability and allows follow-up", func(t *testing.T) {
		client(t, func(t *testing.T, f *fixture) {
			f.start(t)
			f.send(t, strings.Replace(askRequest, `"p"`, `"busy"`, 1))
			f.expect(t, `"error"`, `"id":"busy"`)
			f.add("user", "alpha")
			f.add("assistant", "working on it")
			f.add("trace", "running tool")
			f.setRuntime(state.Runtime{Activity: state.Working, SignalAt: time.Now()})

			// Invalid cancel sessionId is ignored.
			f.send(t, strings.Replace(cancelNote, `"s"`, `"wrong"`, 1))
			f.expect(t)

			// Cancel dispatches Ctrl-C, emits unseen progress, and waits for confirmed stop.
			f.send(t, cancelNote)
			out := f.expect(t, `"text":"working on it"`)
			if strings.Contains(out, "stopReason") {
				t.Fatalf("claimed cancelled before termination was confirmed: %s", out)
			}
			// Duplicate session/cancel while cancelling must not send another Ctrl-C.
			f.send(t, cancelNote)
			f.expect(t)
			ops := f.sent()
			if len(ops) != 2 || !ops[1].interrupt || ops[1].expectInputSeq != 1 {
				t.Fatalf("unexpected interrupt ops: %+v", ops)
			}

			// Still working -> still no cancelled response.
			time.Sleep(time.Second)
			f.expect(t)

			// Harness aborts cleanly and stabilizes across 2 polls.
			f.stop()
			time.Sleep(time.Second)
			f.expect(t, `"id":"p"`, `"stopReason":"cancelled"`)

			// Connection stays open and follow-up prompt succeeds cleanly.
			f.send(t, promptReq("next", "s", "beta"))
			f.add("user", "beta")
			f.add("assistant", "beta reply")
			f.stop()
			time.Sleep(time.Second)
			f.expect(t, `"id":"next"`, `"text":"beta reply"`, `"stopReason":"end_turn"`)
		})
	})

	t.Run("already completed turn reconciles final update and returns end_turn without interrupt", func(t *testing.T) {
		client(t, func(t *testing.T, f *fixture) {
			f.start(t)
			f.add("user", "alpha")
			f.add("assistant", "final answer")
			f.stop()

			f.send(t, cancelNote)
			f.expect(t, `"text":"final answer"`)
			time.Sleep(time.Second)
			out := f.expect(t, `"id":"p"`, `"stopReason":"end_turn"`)
			if strings.Contains(out, "cancelled") {
				t.Fatalf("returned cancelled for already completed turn: %s", out)
			}
			if len(f.sent()) != 1 {
				t.Fatalf("interrupted already completed turn: %+v", f.sent())
			}
		})
	})

	refusalCases := []struct {
		name      string
		setup     func(*fixture)
		wantChunk string
	}{
		{"no echo", func(*fixture) {}, ""},
		{"other user", func(f *fixture) { f.add("user", "alpha"); f.add("user", "other") }, ""},
		{"waiting", func(f *fixture) {
			f.add("user", "alpha")
			f.setRuntime(state.Runtime{Activity: state.Working, SignalAt: time.Now(), Waiting: "input"})
		}, ""},
		{"feed waiting", func(f *fixture) {
			f.add("user", "alpha")
			f.mu.Lock()
			f.ready.FeedPhase = "waiting"
			f.mu.Unlock()
		}, ""},
		{"native prompt", func(f *fixture) {
			f.add("user", "alpha")
			f.mu.Lock()
			f.ready.NativePrompt = true
			f.mu.Unlock()
		}, ""},
		{"idle without answer", func(f *fixture) { f.add("user", "alpha"); f.stop() }, ""},
		{"inferred idle", func(f *fixture) {
			f.add("user", "alpha")
			f.setRuntime(state.Runtime{Activity: state.Idle, SignalAt: time.Now()})
		}, ""},
		{"already answered while working", func(f *fixture) {
			f.add("user", "alpha")
			f.add("assistant", "finished")
		}, `"text":"finished"`},
		{"stale run", func(f *fixture) {
			f.add("user", "alpha")
			f.mu.Lock()
			f.view.RunID = "replacement"
			f.mu.Unlock()
		}, ""},
		{"inferred working", func(f *fixture) {
			f.add("user", "alpha")
			f.setRuntime(state.Runtime{Activity: state.Working})
		}, ""},
		{"another writer before cancel", func(f *fixture) {
			f.add("user", "alpha")
			f.mu.Lock()
			f.ready.InputSeq = 99
			f.mu.Unlock()
		}, ""},
		{"PTY not ready", func(f *fixture) {
			f.add("user", "alpha")
			f.mu.Lock()
			f.ready.PTYReady = false
			f.mu.Unlock()
		}, ""},
		{"interrupt unsupported", func(f *fixture) {
			f.add("user", "alpha")
			f.mu.Lock()
			f.view.Capabilities.Interrupt = false
			f.mu.Unlock()
		}, ""},
	}
	for _, tc := range refusalCases {
		t.Run("refusal/"+tc.name, func(t *testing.T) {
			client(t, func(t *testing.T, f *fixture) {
				f.start(t)
				f.setRuntime(state.Runtime{Activity: state.Working, SignalAt: time.Now()})
				tc.setup(f)
				f.send(t, cancelNote)
				want := []string{`"id":"p"`, `"error"`, `"code":-32000`}
				if tc.wantChunk != "" {
					want = append(want, tc.wantChunk)
				}
				out := f.expect(t, want...)
				if strings.Contains(out, "stopReason") || strings.Contains(out, `"result"`) {
					t.Fatalf("refused cancel falsely returned result/stopReason: %s", out)
				}
				if len(f.sent()) != 1 {
					t.Fatalf("unsafe interrupt on refusal %s: %+v", tc.name, f.sent())
				}
			})
		})
	}

	postDispatchCases := []struct {
		name  string
		setup func(*fixture)
		after func(*fixture)
		wait  time.Duration
		want  string
	}{
		{
			name:  "failed Ctrl-C dispatch",
			setup: func(f *fixture) { f.mu.Lock(); f.interruptErr = service.ErrNotReady; f.mu.Unlock() },
			want:  "not confirmed",
		},
		{
			name: "unconfirmed timeout while working",
			wait: 16 * time.Second,
			want: "not confirmed before timeout",
		},
		{
			name: "inferred idle never confirms cancel",
			after: func(f *fixture) {
				f.mu.Lock()
				f.ready.Runtime.Activity = state.Idle
				f.ready.Runtime.StoppedAt = time.Time{}
				f.ready.Runtime.Done = false
				f.mu.Unlock()
			},
			wait: 16 * time.Second,
			want: "not confirmed before timeout",
		},
		{
			name: "run changed during cancel",
			after: func(f *fixture) {
				f.mu.Lock()
				f.view.RunID = "replacement"
				f.mu.Unlock()
			},
			wait: time.Second,
			want: "run changed",
		},
		{
			name: "another writer during cancel",
			after: func(f *fixture) {
				f.mu.Lock()
				f.ready.InputSeq = 77
				f.mu.Unlock()
			},
			wait: time.Second,
			want: "Concurrent input arrived during cancel",
		},
		{
			name: "waiting during cancel",
			after: func(f *fixture) {
				f.mu.Lock()
				f.ready.Runtime.Waiting = "input"
				f.mu.Unlock()
			},
			wait: time.Second,
			want: "native input",
		},
		{
			name: "assistant output race after Ctrl-C returns error not cancelled",
			after: func(f *fixture) {
				f.add("assistant", "partial or final")
				f.stop()
			},
			wait: 2 * time.Second,
			want: "Cancel outcome uncertain",
		},
	}
	for _, tc := range postDispatchCases {
		t.Run("post-dispatch/"+tc.name, func(t *testing.T) {
			client(t, func(t *testing.T, f *fixture) {
				f.start(t)
				f.add("user", "alpha")
				f.setRuntime(state.Runtime{Activity: state.Working, SignalAt: time.Now()})
				if tc.setup != nil {
					tc.setup(f)
				}
				f.send(t, cancelNote)
				if tc.after != nil {
					tc.after(f)
				}
				if tc.wait > 0 {
					time.Sleep(tc.wait)
				}
				out := f.expect(t, `"id":"p"`, `"error"`, `"code":-32000`, tc.want)
				if strings.Contains(out, "stopReason") {
					t.Fatalf("uncertain cancel returned stopReason: %s", out)
				}
				if ops := f.sent(); len(ops) != 2 || !ops[1].interrupt {
					t.Fatalf("expected single interrupt attempt: %+v", ops)
				}
			})
		})
	}

	t.Run("disconnect never interrupts", func(t *testing.T) {
		client(t, func(t *testing.T, f *fixture) {
			f.start(t)
			f.add("user", "alpha")
			f.setRuntime(state.Runtime{Activity: state.Working, SignalAt: time.Now()})
			f.in.Close()
			f.expect(t)
			if len(f.sent()) != 1 {
				t.Fatalf("disconnect sent interrupt: %+v", f.sent())
			}
		})
	})
}

func TestUnchangedWorkingFileSkipsFullReads(t *testing.T) {
	journal, err := os.CreateTemp(t.TempDir(), "journal")
	if err != nil {
		t.Fatal(err)
	}
	defer journal.Close()
	file, err := journal.Stat()
	if err != nil {
		t.Fatal(err)
	}
	client(t, func(t *testing.T, f *fixture) {
		f.start(t)
		f.add("user", "alpha")
		f.mu.Lock()
		f.ready.Runtime.Activity, f.ready.File = state.Working, file
		f.mu.Unlock()
		time.Sleep(time.Second)
		f.expect(t)
		reads := f.readCount()
		time.Sleep(20 * time.Second)
		f.expect(t)
		if got := f.readCount(); got != reads {
			t.Fatalf("re-read unchanged prefix %d times", got-reads)
		}
		f.add("assistant", "late answer")
		f.stop()
		time.Sleep(time.Second)
		f.expect(t, "late answer", "end_turn")
	})
}
