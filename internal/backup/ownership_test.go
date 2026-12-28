package backup_test

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/agentswitch-org/ax/internal/axdir"
	"github.com/agentswitch-org/ax/internal/backup"
	"github.com/agentswitch-org/ax/internal/convert"
	"github.com/agentswitch-org/ax/internal/live"
	"github.com/agentswitch-org/ax/internal/meta"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/session"
)

func TestRestoreProtectsSwitchedPi(t *testing.T) {
	if os.Getenv("AX_TEST_PI_PROCESS") == "1" {
		_, _ = io.Copy(io.Discard, os.Stdin)
		return
	}
	home, cfg := fixtureHost(t, "pi")
	id := seedPiFixture(t, home, home).sessionID
	store := t.TempDir()
	archive, err := backup.Create(t.Context(), cfg, backup.CreateOptions{Target: store, Sessions: []string{id}})
	if err != nil || archive.Partial || archive.SessionCount != 1 {
		t.Fatalf("archive: %+v %v", archive, err)
	}
	owner := fixtureSession(t, cfg, id)
	original, err := os.ReadFile(owner.File)
	if err != nil {
		t.Fatal(err)
	}
	current := append(original, []byte(`{"type":"message","id":"latest","message":{"role":"user","content":"unsaved in backup"}}`+"\n")...)
	putFixture(t, owner.File, string(current))

	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestRestoreProtectsSwitchedPi$")
	cmd.Env = append(os.Environ(), "AX_TEST_PI_PROCESS=1")
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { stdin.Close(); cmd.Wait() })
	pid := cmd.Process.Pid
	birth := live.ProcessStartedAt(pid)
	if err := live.StartDirect(parentID, pid, "pi --session-id "+parentID+" --extension /state/ax/pi-tui/route.ts"); err != nil {
		t.Fatal(err)
	}
	route := func(active string) {
		t.Helper()
		putFixture(t, filepath.Join(axdir.State("pi-tui"), strconv.Itoa(pid)), parentID+"\t"+active)
		panes := []mux.Pane{{ID: "%4", Locator: "test:1.0", Tag: parentID, Cmd: "node", Agent: "pi", PID: pid}}
		mux.IdentifyPanes(panes, cfg.Harnesses)
		if !panes[0].SessionVerified || panes[0].SessionID != active {
			t.Fatalf("AX did not verify the current Pi ID: %+v", panes[0])
		}
	}
	opts := backup.RestoreOptions{From: store, ArchiveRef: archive.Filename, All: true, Conflict: backup.ConflictOverwrite, DryRun: true}
	route(parentID)
	if r, err := backup.Restore(t.Context(), cfg, opts); err != nil || r.Overwritten != 1 {
		t.Fatalf("unrelated launch blocked dormant B: %+v %v", r, err)
	}
	route(id) // /new changed the current conversation, not the launch record or PID.
	if live.LaunchPendingOrRunning(id) || fixtureSession(t, cfg, id).LivePane != "" {
		t.Fatal("B should have neither a launch record nor an indexed LivePane")
	}
	for _, dry := range []bool{true, false} {
		opts.DryRun = dry
		r, err := backup.Restore(t.Context(), cfg, opts)
		if err != nil || r.Errors != 1 || r.Overwritten != 0 || len(r.Items) != 1 || !strings.Contains(r.Items[0].Error, "active Session "+id) {
			t.Fatalf("dry=%t: %+v %v", dry, r, err)
		}
		if got, err := os.ReadFile(owner.File); err != nil || !bytes.Equal(got, current) {
			t.Fatalf("dry=%t: changed B's bytes: %v", dry, err)
		}
		if launch, active := live.PiRoute(pid); launch != parentID || active != id || birth.IsZero() || !birth.Equal(live.ProcessStartedAt(pid)) {
			t.Fatalf("dry=%t: lost PID %d or its A -> B report: %q -> %q", dry, pid, launch, active)
		}
	}
	route(parentID)
	if r, err := backup.Restore(t.Context(), cfg, opts); err != nil || r.Overwritten != 1 {
		t.Fatalf("switching away did not release B: %+v %v", r, err)
	}
}

func TestRestoreProtectsClaimWithoutRoute(t *testing.T) {
	home, cfg := fixtureHost(t, "pi")
	id := seedPiFixture(t, home, home).sessionID
	owner := fixtureSession(t, cfg, id)
	before, err := os.ReadFile(owner.File)
	if err != nil {
		t.Fatal(err)
	}
	rec := canonical(id, "pi", home)
	restore := func(policy backup.ConflictPolicy, dry bool) backup.ImportResult {
		return backup.ImportSession(cfg, rec, []session.Session{owner}, backup.ImportOptions{Conflict: policy, DryRun: dry})
	}
	t.Run("identity gap", func(t *testing.T) {
		release, err := live.Claim(id)
		if err != nil {
			t.Fatal(err)
		}
		defer release()
		for _, dry := range []bool{true, false} {
			r := restore(backup.ConflictOverwrite, dry)
			if r.Status != "error" || !strings.Contains(r.Error, "active Session "+id) {
				t.Fatalf("dry=%t: %+v", dry, r)
			}
		}
		if r := restore(backup.ConflictSkip, false); r.Status != "skipped" {
			t.Fatal(r)
		}
		if r := restore(backup.ConflictFork, false); r.Status != "forked" || r.RestoredID == id {
			t.Fatal(r)
		}
		if got, err := os.ReadFile(owner.File); err != nil || !bytes.Equal(got, before) {
			t.Fatalf("changed claimed journal: %v", err)
		}
	})
	if r := restore(backup.ConflictOverwrite, false); r.Status != "overwritten" {
		t.Fatal(r)
	}
	if got, err := os.ReadFile(owner.File); err != nil || !bytes.Contains(got, []byte("replacement")) {
		t.Fatalf("released journal not replaced: %s %v", got, err)
	}
}

func TestDestinationIDsReachNativeRoutes(t *testing.T) {
	for _, format := range []string{"pi", "omp", "opencode"} {
		t.Run(format, func(t *testing.T) {
			from := "opencode"
			if format == "opencode" {
				from = "pi"
			}
			srcHome, srcCfg := fixtureHost(t, from)
			seed := builtinAcceptanceFixtures[from](t, srcHome, srcHome)
			src := fixtureSession(t, srcCfg, seed.sessionID)
			rec, err := backup.ExportSession(srcCfg, srcCfg.Harnesses[0], src, backup.ExportOptions{IncludeNative: true})
			if err != nil {
				t.Fatal(err)
			}
			conv, err := convert.Load(from, src)
			if err != nil {
				t.Fatal(err)
			}

			home, cfg := fixtureHost(t, format)
			h := cfg.Harnesses[0]
			check := func(id string) session.Session {
				t.Helper()
				if id == src.ID {
					t.Fatalf("retained incompatible %s ID %q", from, id)
				}
				row := fixtureSession(t, cfg, id)
				assertSessionTurnsContain(t, format, row, seed.userText, seed.replyText)
				pid := os.Getpid()
				report := id
				if format != "opencode" {
					start := live.StartPi
					if format == "omp" {
						start = live.StartOMP
					}
					if err := start(id, pid); err != nil {
						t.Fatalf("launch %q: %v", id, err)
					}
					report = id + "\t" + id
				}
				putFixture(t, axdir.StatePath(format+"-tui", strconv.Itoa(pid)), report)
				if active, ok := live.SupervisedIdentity(h, id, row.Dir, pid, nil); !ok || active != id {
					t.Fatalf("native route for %q: %q, %t", id, active, ok)
				}
				return row
			}
			if _, err := convert.WriteWithID(conv, h, src.ID, true); err == nil || len(session.IndexSaved(cfg)) != 0 {
				t.Fatalf("wrote incompatible explicit ID %q: %v", src.ID, err)
			}
			written, err := convert.Write(conv, h, true)
			if err != nil {
				t.Fatal(err)
			}
			check(written.ID)
			opts := backup.ImportOptions{TargetHarness: h.Name, DirOverride: home, AllowLoss: true}
			restored := backup.ImportSession(cfg, rec, session.IndexSaved(cfg), opts)
			if restored.Status != "restored" || restored.UsedNative || !strings.Contains(meta.Load(restored.RestoredID).RestoredFrom, src.ID) {
				t.Fatalf("cross-format restore: %+v", restored)
			}
			row := check(restored.RestoredID)
			native, err := backup.ExportSession(cfg, h, row, backup.ExportOptions{IncludeNative: true})
			if err != nil {
				t.Fatal(err)
			}
			opts.Conflict = backup.ConflictFork
			fork := backup.ImportSession(cfg, native, session.IndexSaved(cfg), opts)
			if fork.Status != "forked" || !fork.UsedNative || fork.RestoredID == row.ID {
				t.Fatalf("native fork: %+v", fork)
			}
			check(fork.RestoredID)
			assertSessionTurnsContain(t, format, fixtureSession(t, cfg, row.ID), seed.userText, seed.replyText)
		})
	}
}

func TestOverwriteChecksNativeOwnersWithoutMux(t *testing.T) {
	for _, format := range []string{"claude", "grok", "codex", "antigravity", "omp", "opencode"} {
		t.Run(format, func(t *testing.T) {
			home, cfg := fixtureHost(t, format)
			id := parentID
			if format == "opencode" {
				id = "ses_nativeOwner"
			}
			rec := canonical(id, format, home)
			rec.Origin.Harness, rec.Summary.Harness = cfg.Harnesses[0].Name, cfg.Harnesses[0].Name
			if r := backup.ImportSession(cfg, rec, nil, backup.ImportOptions{}); r.Status != "restored" {
				t.Fatal(r)
			}
			owner := fixtureSession(t, cfg, id)
			pid := os.Getpid()
			birth := live.ProcessStartedAt(pid)
			switch format {
			case "claude":
				putFixture(t, filepath.Join(home, ".claude", "sessions", strconv.Itoa(pid)+".json"), fmt.Sprintf(`{"pid":%d,"sessionId":%q,"startedAt":%d}`, pid, id, birth.UnixMilli()))
			case "grok":
				putFixture(t, filepath.Join(home, ".grok", "active_sessions.json"), fmt.Sprintf(`[{"pid":%d,"session_id":%q,"pid_start":%d}]`, pid, id, birth.UnixMicro()))
			case "omp":
				path := filepath.Join(axdir.State("omp-tui"), strconv.Itoa(pid))
				if err := live.StartOMP(childID, pid); err != nil {
					t.Fatal(err)
				}
				putFixture(t, path, childID+"\t"+id)
			case "opencode":
				putFixture(t, filepath.Join(axdir.State("opencode-tui"), strconv.Itoa(pid)), id)
			case "codex", "antigravity":
				path := filepath.Join(home, ".codex", "thread-writer-locks", id+".lock")
				if format == "antigravity" {
					path = filepath.Join(filepath.Dir(owner.Database), "presence", id+".lock")
				}
				putFixture(t, path, "")
				f, err := os.OpenFile(path, os.O_RDWR, 0)
				if err != nil {
					t.Fatal(err)
				}
				defer f.Close()
				if err := axdir.Lock(f, false); err != nil {
					t.Fatal(err)
				}
			}
			for _, dry := range []bool{true, false} {
				r := backup.ImportSession(cfg, rec, []session.Session{owner}, backup.ImportOptions{Conflict: backup.ConflictOverwrite, DryRun: dry})
				if r.Status != "error" || !strings.Contains(r.Error, "active Session "+id) {
					t.Fatalf("dry=%t: %+v", dry, r)
				}
			}
		})
	}
}
