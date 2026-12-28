//go:build darwin || linux

package app

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/broker"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/finder"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/service"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/state"
	"github.com/google/uuid"
)

// Re-enter the real CLI handoffs in a separate process, including exec and
// viewer detach. Only the harness executable is replaced by a local fixture.
func TestAdoptionClient(t *testing.T) {
	a := App{mux: mux.New("none")}
	switch os.Getenv("AX_TEST_ADOPTION") {
	case "attach":
		a.Attach([]string{os.Getenv("AX_TEST_ID")})
	case "pick":
		cfg, err := config.Load()
		if err != nil {
			t.Fatal(err)
		}
		rows := session.Index(cfg)
		if len(rows) != 1 {
			t.Fatalf("expected one saved Session, got %v", rows)
		}
		a.act(finder.Choice{Config: cfg, Sessions: rows, Picked: rows})
	case "new":
		a.LaunchNative(os.Getenv("AX_TEST_HARNESS"), nil)
	case "print":
		a.LaunchNative("claude", []string{"--print", "hello"})
	}
}

func adoptionHome(t *testing.T) string {
	t.Helper()
	home := isolate(t)
	for _, key := range config.StoreEnvironmentKeys() {
		t.Setenv(key, "")
	}
	t.Setenv("XDG_RUNTIME_DIR", home)
	t.Setenv("XDG_DATA_HOME", filepath.Join(home, ".local", "share"))
	t.Setenv("AX_SESSION_ID", "")
	t.Setenv("PATH", home+":/bin:/usr/bin")
	t.Setenv("GORACE", "atexit_sleep_ms=0")
	writeAppCfg(t, "offline=true\nauto_stores=false\nmux='none'\n")
	t.Cleanup(func() {
		for _, info := range broker.List() {
			if err := broker.Stop(context.Background(), info.ID, info.RunID); err != nil {
				t.Error(err)
			}
		}
	})
	return home
}

func adoptionFile(t *testing.T, path, data string, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(data), mode); err != nil {
		t.Fatal(err)
	}
}

// Write the harness's own store, with no AX metadata, launch receipt, or mux.
func externalHistory(t *testing.T, home, dir, name, id string) string {
	t.Helper()
	write := func(path, data string) string {
		path = filepath.Join(home, path)
		adoptionFile(t, path, data+"\n", 0600)
		return path
	}
	database := func(path, schema, insert string, args ...any) string {
		path = filepath.Join(home, path)
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		db, err := sql.Open("sqlite", path)
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		if _, err := db.Exec(schema); err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(insert, args...); err != nil {
			t.Fatal(err)
		}
		return path
	}
	switch name {
	case "claude":
		return write(".claude/projects/project/"+id+".jsonl", fmt.Sprintf(`{"type":"user","sessionId":%q,"cwd":%q,"message":{"role":"user","content":"external history"}}`, id, dir))
	case "pi", "omp":
		header := fmt.Sprintf(`{"type":"session","version":3,"id":%q,"cwd":%q}`, id, dir)
		if name == "omp" {
			header = "{\"type\":\"title\",\"title\":\"saved\"}\n" + header
		}
		return write("."+name+"/agent/sessions/project/saved_"+id+".jsonl", header+`
{"type":"message","message":{"role":"user","content":"external history"}}`)
	case "codex":
		return write(".codex/sessions/2026/01/01/rollout-2026-01-01T00-00-00-"+id+".jsonl", fmt.Sprintf(`{"type":"session_meta","payload":{"id":%q,"cwd":%q}}
{"type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"external history"}]}}`, id, dir))
	case "grok":
		base := ".grok/sessions/group/" + id
		write(base+"/summary.json", fmt.Sprintf(`{"info":{"id":%q,"cwd":%q}}`, id, dir))
		return write(base+"/updates.jsonl", fmt.Sprintf(`{"method":"session/update","params":{"sessionId":%q,"update":{"sessionUpdate":"user_message_chunk","content":{"type":"text","text":"external history"}}}}`, id))
	case "agy":
		base := ".gemini/antigravity-cli"
		workspace := url.URL{Scheme: "file", Path: dir}
		database(base+"/conversation_summaries.db", `CREATE TABLE conversation_summaries (conversation_id TEXT PRIMARY KEY, title TEXT, preview TEXT, workspace_uris TEXT, last_modified_time DATETIME, parent_conversation_id TEXT)`, `INSERT INTO conversation_summaries VALUES (?, 'saved', '', ?, '2026-01-01T00:00:00Z', '')`, id, fmt.Sprintf("[%q]", workspace.String()))
		return write(base+"/brain/"+id+"/.system_generated/logs/transcript_full.jsonl", `{"step_index":0,"type":"USER_INPUT","content":"external history"}`)
	case "opencode":
		return database(".local/share/opencode/opencode.db", `CREATE TABLE session_v2 (id TEXT, directory TEXT, title TEXT, model TEXT, cost REAL, tokens_input INT, tokens_output INT, tokens_cache_read INT, tokens_cache_write INT, time_updated INT);
CREATE TABLE session_message (id TEXT, session_id TEXT, type TEXT, seq INT, time_created INT, data TEXT);
CREATE TABLE session_part (message_id TEXT, session_id TEXT, ordinal INT, type TEXT, data TEXT);
INSERT INTO session_message VALUES ('u','ses_external','user',1,1000,'{"text":"external history"}');`, `INSERT INTO session_v2 (id, directory, time_updated) VALUES (?, ?, 1000)`, id, dir)
	}
	t.Fatalf("missing native fixture for %s", name)
	return ""
}

const adoptionHarness = `#!/bin/sh
set -eu
name=${0##*/}
if [ "$name" = omp ] && [ "$1" = session ]; then
  echo '{"held":[],"unknown":[]}'
  exit
fi
test -t 0 && test -t 1 || exit 1
test "$AX_SESSION_ID" = "$AX_TEST_ID"
test . -ef "$HOME/work dir"
case "$name" in
  claude|omp) test "$1" = --resume; test "$2" = "$AX_TEST_SOURCE" ;;
  pi) test "$1" = --session; test "$2" = "$AX_TEST_SOURCE" ;;
  codex) test "$1" = resume; test "$2" = "$AX_TEST_ID" ;;
  grok) test "$1" = --resume; test "$2" = "$AX_TEST_ID" ;;
  agy) test "$1" = --conversation; test "$2" = "$AX_TEST_ID" ;;
  opencode) test "$OPENCODE_DB" = "$AX_TEST_SOURCE"; test "$*" = "--session $AX_TEST_ID --standalone" ;;
  *) exit 1 ;;
esac
case "$name" in
  pi|omp) test "$3" = --extension; test -f "$4"
    printf '%s\t%s' "$AX_TEST_ID" "$AX_TEST_ID" > "$XDG_STATE_HOME/ax/$name-tui/$$" ;;
esac
echo "$$" >> "$HOME/runs"
echo READY
read -r line
`

func TestExternalHistoryAdoption(t *testing.T) {
	for _, h := range config.Default().Harnesses {
		t.Run(h.Name, func(t *testing.T) {
			home := adoptionHome(t)
			dir := filepath.Join(home, "work dir")
			if err := os.Mkdir(dir, 0700); err != nil {
				t.Fatal(err)
			}
			id := uuid.NewString()
			if h.Name == "opencode" {
				id = "ses_external"
			}
			source := externalHistory(t, home, dir, h.Name, id)
			t.Setenv("AX_TEST_SOURCE", source)
			t.Setenv("AX_TEST_ID", id)
			t.Setenv("AX_TEST_ADOPTION", "attach")
			adoptionFile(t, filepath.Join(home, h.Name), adoptionHarness, 0700)
			m := mux.New("none")
			svc := service.New(service.Options{Mux: m, LocalOnly: true, AllowHeadless: true})
			ctx := t.Context()
			check := func(run string) {
				t.Helper()
				rep := censusList(t, m)
				if len(rep.Sessions) != 1 {
					t.Fatalf("lost or forked history: %+v", rep.Sessions)
				}
				s := rep.Sessions[0]
				if s.ID != id || s.Dir != dir || s.Harness != h.Name || s.Managed != (run != "") || s.ManagedRunID != run || (s.State == state.Live) != (run != "") {
					t.Fatalf("want %s run %q: %+v", id, run, s)
				}
				turns, err := svc.Turns(ctx, id, 5, false)
				if err != nil || len(turns) != 1 || turns[0].Role != "user" || turns[0].Text != "external history" {
					t.Fatalf("transcript changed: %+v, %v", turns, err)
				}
			}
			check("")
			cmd := nativeExecCommand([]string{os.Args[0], "-test.run=^TestAdoptionClient$"})
			first := runManagedViewer(t, cmd, home, id)
			check(first.RunID)
			if err := broker.Stop(ctx, id, first.RunID); err != nil {
				t.Fatal(err)
			}
			check("")
			t.Setenv("AX_TEST_ADOPTION", "pick")
			picked := runManagedViewer(t, cmd, home, id)
			check(picked.RunID)
			if err := broker.Stop(ctx, id, picked.RunID); err != nil {
				t.Fatal(err)
			}
			t.Setenv("AX_TEST_ADOPTION", "attach")
			plan, err := svc.PlanSessionTerminal(ctx, id, service.TerminalOptions{Resume: true})
			if err != nil || plan.Mode != service.ManagedTerminalMode || len(broker.List()) != 0 {
				t.Fatalf("Web resume before upgrade: %+v, %v", plan, err)
			}
			ready, err := svc.FinalizeSessionTerminal(ctx, plan)
			if err != nil || ready.SessionID != id || ready.RunID == "" || ready.RunID == first.RunID {
				t.Fatalf("Web resume: %+v, %v", ready, err)
			}
			if err := svc.Resume(ctx, service.ResumeOptions{ID: id, NoFocus: true}); err != nil {
				t.Fatal(err)
			}
			joined := runManagedViewer(t, cmd, home, id)
			if joined.RunID != ready.RunID {
				t.Fatalf("another run on join: %+v", joined)
			}
			check(ready.RunID)
			if data, err := os.ReadFile(filepath.Join(home, "runs")); err != nil || string(data) != fmt.Sprintf("%d\n%d\n%d\n", first.PID, picked.PID, joined.PID) {
				t.Fatalf("unexpected starts: %q, %v", data, err)
			}
		})
	}
}

func TestAdoptionCollisions(t *testing.T) {
	for _, name := range []string{"pi", "omp"} {
		t.Run(name, func(t *testing.T) {
			home := adoptionHome(t)
			id := uuid.NewString()
			file := externalHistory(t, home, home, "pi", id)
			if name == "pi" {
				adoptionFile(t, filepath.Join(filepath.Dir(file), "other_"+id+".jsonl"), fmt.Sprintf(`{"type":"session","id":%q,"cwd":%q}`, id, home), 0600)
			} else {
				externalHistory(t, home, home, name, id)
			}
			cfg, err := config.Load()
			if err != nil {
				t.Fatal(err)
			}
			rows := session.Index(cfg)
			m := &recordingWindowMux{}
			if len(rows) == 0 {
				t.Fatal("missing collision fixtures")
			}
			if n, err := (App{mux: m}).openWindows(cfg, rows[:1], rows, nil); n != 0 || !errors.Is(err, service.ErrAmbiguousID) || len(m.opens) != 0 {
				t.Fatalf("picker: %d, %v, %+v", n, err, m.opens)
			}
			svc := service.New(service.Options{Mux: m, LocalOnly: true})
			if err := svc.Resume(t.Context(), service.ResumeOptions{ID: id}); !errors.Is(err, service.ErrAmbiguousID) || len(m.opens) != 0 {
				t.Fatalf("service: %v, %+v", err, m.opens)
			}
			t.Setenv("AX_TEST_ADOPTION", "attach")
			t.Setenv("AX_TEST_ID", id)
			if out, err := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestAdoptionClient$").CombinedOutput(); err == nil || !strings.Contains(string(out), "ambiguous") {
				t.Fatalf("CLI: %v, %s", err, out)
			}
		})
	}
}

func TestAdoptionTerminalRequired(t *testing.T) {
	home := adoptionHome(t)
	id := uuid.NewString()
	externalHistory(t, home, home, "claude", id)
	t.Setenv("AX_TEST_ID", id)
	t.Setenv("AX_TEST_HARNESS", "claude")
	adoptionFile(t, filepath.Join(home, "claude"), "#!/bin/sh\necho direct:\"$3\"\n", 0700)
	for _, mode := range []string{"new", "attach", "print"} {
		t.Setenv("AX_TEST_ADOPTION", mode)
		ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
		out, err := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestAdoptionClient$").CombinedOutput()
		cancel()
		if mode == "print" {
			if err != nil || string(out) != "direct:--print\n" {
				t.Fatalf("print: %q, %v", out, err)
			}
		} else if err == nil || !strings.Contains(string(out), "--detach") || strings.Contains(string(out), "direct:") {
			t.Fatalf("%s silently launched without a viewer: %q, %v", mode, out, err)
		}
	}
}

func TestAdoptionInteractiveLaunch(t *testing.T) {
	for _, h := range config.Default().Harnesses {
		t.Run(h.Name, func(t *testing.T) {
			home := adoptionHome(t)
			t.Setenv("AX_TEST_HARNESS", h.Name)
			t.Setenv("AX_TEST_ADOPTION", "new")
			adoptionFile(t, filepath.Join(home, h.Name), `#!/bin/sh
set -eu
test -n "$AX_SESSION_ID"
case "${0##*/}" in
  pi|omp) printf '%s\t%s' "$AX_SESSION_ID" "$AX_SESSION_ID" > "$XDG_STATE_HOME/ax/${0##*/}-tui/$$" ;;
esac
echo READY
read -r line
`, 0700)
			cmd := nativeExecCommand([]string{os.Args[0], "-test.run=^TestAdoptionClient$"})
			first := runManagedViewer(t, cmd, home, "")
			if current, ok := broker.Lookup(first.ID); !ok || current.Harness != h.Name || current.RunID != first.RunID || len(current.Clients) != 0 {
				t.Fatalf("launch did not survive detach: %+v", current)
			}
			svc := service.New(service.Options{Mux: mux.New("none"), LocalOnly: true})
			res, err := svc.Launch(t.Context(), service.LaunchOptions{Harness: h.Name, Dir: home})
			if err != nil {
				t.Fatal(err)
			}
			info, ok := broker.Lookup(res.ID)
			if !ok || info.Harness != h.Name || len(info.Clients) != 0 || info.RunID == first.RunID || info.RunID == "" {
				t.Fatalf("expected a separate detached owner, got %+v", info)
			}
			t.Setenv("AX_TEST_ADOPTION", "attach")
			t.Setenv("AX_TEST_ID", res.ID)
			if joined := runManagedViewer(t, cmd, home, res.ID); joined.RunID != info.RunID || joined.PID != info.PID {
				t.Fatalf("detached launch was replaced: %+v", joined)
			}
		})
	}
}
