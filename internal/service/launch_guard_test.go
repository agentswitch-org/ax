//go:build darwin || linux

package service

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/agentswitch-org/ax/internal/axdir"
	"github.com/agentswitch-org/ax/internal/broker"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/harness"
	"github.com/agentswitch-org/ax/internal/live"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/session"
)

func TestResumeNativeWriterVeto(t *testing.T) {
	const launch = "075990c7-2c88-40ac-ad01-a55d033c42d3"
	for _, format := range []string{"claude", "codex", "pi", "omp", "opencode", "grok", "agy"} {
		t.Run(format, func(t *testing.T) {
			_, root := managedFixture(t)
			for _, key := range config.StoreEnvironmentKeys() {
				t.Setenv(key, "")
			}
			t.Setenv("PATH", root+":/bin:/usr/bin")
			write := func(path, data string) {
				t.Helper()
				if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, []byte(data), 0700); err != nil {
					t.Fatal(err)
				}
			}
			write(config.Path(), "auto_stores=false\noffline=true\n")
			cfg, err := config.Load()
			if err != nil {
				t.Fatal(err)
			}
			h, _ := harness.LookupConfig(cfg.Harnesses, format)
			id := "cfe738ab-4f68-43bb-98a1-10e590446bfe"
			if format == "opencode" {
				id = "ses_writer"
			}
			row := session.Session{Details: session.Details{ID: id, Harness: format, Dir: root}, Format: format, Isolated: format == "opencode"}
			row.File = filepath.Join(root, "saved.jsonl")
			if format == "codex" {
				row.File = filepath.Join(root, ".codex", "sessions", "2026", "01", "01", "rollout-"+id+".jsonl")
			}
			if format == "agy" {
				row.Format = h.Format
				row.Database = filepath.Join(root, ".gemini", "antigravity-cli", "conversation_summaries.db")
			}
			write(row.File, fmt.Sprintf(`{"type":"session","id":%q}`, id))
			write(filepath.Join(root, format), `#!/bin/sh
if [ "$1" = session ]; then
  if [ -f "$HOME/held" ]; then echo '{"held":["writer"],"unknown":[]}'; else echo '{"held":[],"unknown":[]}'; fi
  exit
fi
echo duplicate > "$HOME/started"
exec /bin/cat
`)
			// Build the plan before another client takes the Session. Placement
			// and successful preflight must not authorize a later PTY start.
			plan, err := resumePlan(cfg, h, row, "", false, "")
			if err != nil {
				t.Fatal(err)
			}
			pid := os.Getpid()
			switch format {
			case "claude":
				path := filepath.Join(root, ".claude", "sessions", strconv.Itoa(pid)+".json")
				registration := func(start int64) {
					write(path, fmt.Sprintf(`{"pid":%d,"startedAt":%d,"sessionId":%q}`, pid, start, id))
				}
				birth := live.ProcessStartedAt(pid).UnixMilli()
				registration(birth - 10000)
				if err := harness.CheckAttachBusy(h, row); err != nil {
					t.Fatalf("recycled PID vetoed a resume: %v", err)
				}
				registration(birth)
			case "grok":
				path := filepath.Join(root, ".grok", "active_sessions.json")
				write(path, "[")
				if err := harness.CheckAttachBusy(h, row); err == nil || !strings.Contains(err.Error(), "active_sessions.json") {
					t.Fatalf("unreadable registry allowed a start: %v", err)
				}
				write(path, fmt.Sprintf(`[{"session_id":%q,"pid":%d,"pid_start":%d}]`, id, pid, live.ProcessStartedAt(pid).UnixMicro()))
			case "codex", "agy":
				lock := filepath.Join(root, ".codex", "thread-writer-locks", id+".lock")
				if format == "agy" {
					lock = filepath.Join(filepath.Dir(row.Database), "presence", id+".lock")
				}
				write(lock, "")
				f, err := os.OpenFile(lock, os.O_RDWR, 0)
				if err != nil {
					t.Fatal(err)
				}
				defer f.Close()
				if err := axdir.Lock(f, false); err != nil {
					t.Fatal(err)
				}
			case "pi":
				if err := live.StartPi(launch, pid); err != nil {
					t.Fatal(err)
				}
				write(axdir.StatePath("pi-tui", strconv.Itoa(pid)), launch+"\t"+id)
			case "omp":
				write(filepath.Join(root, "held"), "")
			case "opencode":
				write(axdir.StatePath("opencode-tui", strconv.Itoa(pid)), id)
				shared := row
				shared.Isolated = false
				if err := harness.CheckAttachBusy(h, shared); err == nil {
					t.Fatal("shared OpenCode TUI was ignored")
				}
			}
			if err := harness.CheckAttachBusy(h, row); err == nil || format == "codex" && !errors.Is(err, mux.ErrSessionInUse) {
				t.Fatalf("native writer check: %v", err)
			}
			m := &fakeMux{active: true}
			svc := New(Options{Mux: m, LoadConfig: func() (config.Config, error) { return cfg, nil }, IndexSessions: func(config.Config) []session.Session { return []session.Session{row} }})
			if err := svc.Resume(t.Context(), ResumeOptions{ID: id, NoFocus: true}); err == nil || len(m.opened)+len(m.sent) != 0 {
				t.Fatalf("writer allowed placement or input: %v", err)
			}
			info, err := harness.StartDetached(t.Context(), h, id, root, plan)
			if err == nil {
				_ = broker.Stop(context.Background(), info.ID, info.RunID)
				t.Fatal("stale plan started a second writer")
			}
			if !strings.Contains(err.Error(), "duplicate") {
				t.Fatalf("wrong supervisor refusal: %v", err)
			}
			if release, err := live.Claim(id); err != nil {
				t.Fatalf("failed start leaked claim: %v", err)
			} else {
				release()
			}
		})
	}
}

func TestAmbiguousOMPReportsVetoWithoutAuthorizingInput(t *testing.T) {
	_, root := managedFixture(t)
	const id = "d9bff839-536c-4539-a2c9-95eaab394e23"
	const launch = "a72e9868-ddbb-42de-b955-0612bdbe71ad"
	other := exec.CommandContext(t.Context(), "/bin/cat")
	in, err := other.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := other.Start(); err != nil {
		t.Fatal(err)
	}
	defer other.Wait()
	defer in.Close()
	for _, pid := range []int{other.Process.Pid, os.Getpid()} {
		if err := live.StartOMP(launch, pid); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(axdir.StatePath("omp-tui", strconv.Itoa(pid)), []byte(launch+"\t"+id), 0600); err != nil {
			t.Fatal(err)
		}
	}
	row := session.Session{Details: session.Details{ID: id, Harness: "omp", Dir: root}, File: filepath.Join(root, "journal.jsonl")}
	if err := os.WriteFile(row.File, []byte(`{"type":"session","id":"`+id+`"}`), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", root)
	if err := os.WriteFile(filepath.Join(root, "omp"), []byte("#!/bin/sh\necho '{\"held\":[],\"unknown\":[]}'\n"), 0700); err != nil {
		t.Fatal(err)
	}
	h, _ := harness.LookupConfig(config.Default().Harnesses, "omp")
	if err := CheckResume(h, row); err == nil || !strings.Contains(err.Error(), "already has Session") {
		t.Fatalf("ambiguous reports ignored: %v", err)
	}
	if owner, ok := live.Lookup(id); ok || owner.PID != 0 {
		t.Fatalf("ambiguous reports selected a process: %+v", owner)
	}
}

func TestLaunchCannotBypassCodexResume(t *testing.T) {
	_, dir := managedFixture(t)
	cfg := config.Default()
	m := &fakeMux{active: true}
	svc := New(Options{Mux: m, LoadConfig: func() (config.Config, error) { return cfg, nil }})
	for _, args := range [][]string{{"resume", "saved"}, {"-p", "profile", "resume", "--last"}} {
		if _, err := svc.Launch(t.Context(), LaunchOptions{Harness: "codex", Dir: dir, Args: args}); err == nil || !strings.Contains(err.Error(), "ax attach") || len(m.opened) != 0 {
			t.Fatalf("unverified Codex launch %q: %v, opened=%v", args, err, m.opened)
		}
	}
}

func TestResumeUnpublishedClaim(t *testing.T) {
	cfg, dir := managedFixture(t)
	row := session.Session{Details: session.Details{ID: "pending", Harness: "fixture", Dir: dir}}
	m := &fakeMux{active: true}
	svc := New(Options{Mux: m, LoadConfig: func() (config.Config, error) { return cfg, nil }, IndexSessions: func(config.Config) []session.Session { return []session.Session{row} }})
	release, err := live.Claim(row.ID)
	if err != nil {
		t.Fatal(err)
	}
	err = svc.Resume(t.Context(), ResumeOptions{ID: row.ID})
	release()
	if !errors.Is(err, axdir.ErrLocked) || len(m.opened) != 0 {
		t.Fatalf("pending claim: %v, opened=%v", err, m.opened)
	}
	if err := svc.Resume(t.Context(), ResumeOptions{ID: row.ID}); err != nil || len(m.opened) != 1 {
		t.Fatalf("released claim: %v, opened=%v", err, m.opened)
	}
}
