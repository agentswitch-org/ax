package backup_test

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/adapter"
	"github.com/agentswitch-org/ax/internal/backup"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/convert"
	"github.com/agentswitch-org/ax/internal/harness"
	"github.com/agentswitch-org/ax/internal/meta"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/google/uuid"
)

// harnessAcceptanceFixtures defines a canonical native seed session for EVERY
// built-in harness in internal/config/harnesses.toml.
//
// CI GATE INVARIANT:
// TestAllBuiltinHarnessesBackupAcceptance iterates over config.Default().Harnesses.
// Adding ANY new built-in harness without implementing full write/import +
// backup export/import support and registering an acceptance fixture here will
// automatically fail CI.
type acceptanceSeed struct {
	sessionID string
	title     string
	model     string
	userText  string
	replyText string
	toolName  string
	toolOut   string
}

type fixtureBuilder func(t *testing.T, home, projectDir string) acceptanceSeed

var builtinAcceptanceFixtures = map[string]fixtureBuilder{
	"claude":      seedClaudeFixture,
	"codex":       seedCodexFixture,
	"pi":          seedPiFixture,
	"omp":         seedOMPFixture,
	"opencode":    seedOpenCodeFixture,
	"grok":        seedGrokFixture,
	"antigravity": seedAntigravityFixture,
}

func isolatedHarnessConfig(home string) config.Config {
	cfg := config.Default()
	cfg.Mux, cfg.Muxes = "process", nil // never probe the developer's mux
	// Bind every built-in harness explicitly to the isolated temp home so tests
	// never touch the workstation's real ~/.claude, ~/.codex, ~/.omp, etc.
	for i := range cfg.Harnesses {
		h := &cfg.Harnesses[i]
		switch h.Format {
		case "claude":
			h.Glob = config.StringList{filepath.Join(home, ".claude", "projects", "*", "*.jsonl")}
		case "codex":
			h.Glob = config.StringList{filepath.Join(home, ".codex", "sessions", "*", "*", "*", "rollout-*.jsonl")}
		case "pi":
			h.Glob = config.StringList{filepath.Join(home, ".pi", "agent", "sessions", "*", "*.jsonl")}
		case "omp":
			h.Glob = config.StringList{filepath.Join(home, ".omp", "agent", "sessions", "*", "*.jsonl")}
		case "grok":
			h.Glob = config.StringList{filepath.Join(home, ".grok", "sessions", "*", "*", "summary.json")}
		case "opencode":
			h.DB = config.StringList{filepath.Join(home, ".local", "share", "opencode", "opencode.db")}
		case "antigravity":
			h.DB = config.StringList{filepath.Join(home, ".gemini", "antigravity-cli", "conversation_summaries.db")}
		}
	}
	userStores := map[string]bool{}
	for _, h := range cfg.Harnesses {
		userStores[h.Name] = true
	}
	config.ResolveStores(&cfg, userStores)
	return cfg
}

// TestAllBuiltinHarnessesBackupAcceptance is the mandatory CI acceptance gate
// enforcing that EVERY built-in harness in config/harnesses.toml supports:
//  1. Adapter capability advertisement (export + import) and convert.SupportsWrite,
//  2. Full backup export into a .axbak ZIP archive + archive verification,
//  3. Lossless native same-harness restore with directory remapping and AX meta preservation,
//  4. Canonical-only (--no-native) same-harness restore,
//  5. Cross-harness restore into another built-in harness,
//  6. Conflict handling (skip, fork, overwrite),
//  7. Re-discovery via session.Index and turn readability via session.Turns.
func TestAllBuiltinHarnessesBackupAcceptance(t *testing.T) {
	defaults := config.Default()
	if len(defaults.Harnesses) == 0 {
		t.Fatal("config.Default().Harnesses returned zero harnesses")
	}

	for _, bh := range defaults.Harnesses {
		bh := bh
		t.Run(bh.Name, func(t *testing.T) {
			// Gate 1: Every built-in harness MUST declare export & import and support convert.Write.
			if !convert.SupportsWrite(bh.Format) {
				t.Fatalf("built-in harness %q (format %q) missing convert.SupportsWrite support", bh.Name, bh.Format)
			}
			adp := harness.ForHarness(bh)
			caps := adp.Capabilities()
			hasExp, hasImp := false, false
			for _, c := range caps {
				if c == adapter.CapExport {
					hasExp = true
				}
				if c == adapter.CapImport {
					hasImp = true
				}
			}
			if !hasExp || !hasImp {
				t.Fatalf("built-in harness adapter %q must advertise CapExport and CapImport (got %v)", bh.Name, caps)
			}

			builder, ok := builtinAcceptanceFixtures[bh.Format]
			if !ok {
				t.Fatalf("built-in harness %q (format %q) has no acceptance fixture registered in builtinAcceptanceFixtures; add one before shipping this harness", bh.Name, bh.Format)
			}

			// Source host environment.
			srcHome := t.TempDir()
			srcState := filepath.Join(srcHome, "state")
			srcProject := filepath.Join(srcHome, "work", "alpha")
			if err := os.MkdirAll(srcProject, 0o700); err != nil {
				t.Fatal(err)
			}
			t.Setenv("HOME", srcHome)
			t.Setenv("USERPROFILE", srcHome)
			t.Setenv("XDG_STATE_HOME", srcState)
			t.Setenv("XDG_CONFIG_HOME", filepath.Join(srcHome, "config"))

			seed := builder(t, srcHome, srcProject)
			srcCfg := isolatedHarnessConfig(srcHome)

			// Save AX custom metadata on the source session.
			if err := meta.Save(seed.sessionID, meta.Meta{
				Name:   "Acceptance " + bh.Name,
				Group:  "ci-gate",
				Labels: []string{"env=lab", "tier=acceptance"},
				Effort: "high",
			}); err != nil {
				t.Fatalf("save source meta: %v", err)
			}

			// Sanity: AX must index our seeded source session first.
			indexed := session.Index(srcCfg)
			if !containsSession(indexed, seed.sessionID) {
				t.Fatalf("source fixture for %s (id=%s) was not discovered by session.Index (got %d sessions)", bh.Name, seed.sessionID, len(indexed))
			}

			backupDir := t.TempDir()
			ctx := context.Background()

			// Step A: Create full backup (native + canonical) AND canonical-only backup (--no-native).
			fullRes, err := backup.Create(ctx, srcCfg, backup.CreateOptions{
				Target:    backupDir,
				Harnesses: []string{bh.Name},
			})
			if err != nil {
				t.Fatalf("Create full backup for %s failed: %v", bh.Name, err)
			}
			if fullRes.SessionCount != 1 {
				t.Fatalf("Create full backup for %s expected 1 session, got %d (warnings=%v)", bh.Name, fullRes.SessionCount, fullRes.Warnings)
			}

			canonRes, err := backup.Create(ctx, srcCfg, backup.CreateOptions{
				Target:    backupDir,
				Harnesses: []string{bh.Name},
				NoNative:  true,
			})
			if err != nil {
				t.Fatalf("Create canonical-only backup for %s failed: %v", bh.Name, err)
			}
			if canonRes.SessionCount != 1 {
				t.Fatalf("Create canonical-only backup for %s expected 1 session, got %d", bh.Name, canonRes.SessionCount)
			}

			// Step B: Verify both archives.
			for _, fname := range []string{fullRes.Filename, canonRes.Filename} {
				vr, _, err := backup.Verify(ctx, srcCfg, fname, backupDir, nil)
				if err != nil || !vr.OK || vr.Verified != 1 {
					t.Fatalf("Verify %s failed: ok=%v verified=%d err=%v errs=%v", fname, vr.OK, vr.Verified, err, vr.Errors)
				}
			}

			// Step C: Inspect full archive manifest.
			manifest, _, err := backup.Inspect(ctx, srcCfg, fullRes.Filename, backupDir, backup.FilterOptions{}, nil)
			if err != nil {
				t.Fatalf("Inspect %s failed: %v", fullRes.Filename, err)
			}
			if len(manifest.Sessions) != 1 || !manifest.Sessions[0].HasNative || manifest.Sessions[0].MessageCount < 2 {
				t.Fatalf("unexpected manifest for %s: %+v", bh.Name, manifest.Sessions)
			}

			// Step D: Restore lossless native backup onto a brand-new host with remapped dir.
			dstHome := t.TempDir()
			if bh.Format == "omp" {
				// Exercise offline journal verification, not the workstation's OMP.
				// The ownership tests supply controlled lease responses.
				t.Setenv("PATH", t.TempDir())
			}
			dstState := filepath.Join(dstHome, "state")
			dstProject := filepath.Join(dstHome, "migrated", "alpha")
			if err := os.MkdirAll(dstProject, 0o700); err != nil {
				t.Fatal(err)
			}
			t.Setenv("HOME", dstHome)
			t.Setenv("USERPROFILE", dstHome)
			t.Setenv("XDG_STATE_HOME", dstState)
			t.Setenv("XDG_CONFIG_HOME", filepath.Join(dstHome, "config"))
			dstCfg := isolatedHarnessConfig(dstHome)

			restored, err := backup.Restore(ctx, dstCfg, backup.RestoreOptions{
				From:       backupDir,
				ArchiveRef: fullRes.Filename,
				All:        true,
				RemapDirs:  map[string]string{filepath.Join(srcHome, "work"): filepath.Join(dstHome, "migrated")},
				Conflict:   backup.ConflictSkip,
			})
			if err != nil {
				t.Fatalf("Restore native %s failed: %v", bh.Name, err)
			}
			if restored.Restored != 1 || restored.Errors != 0 || !restored.Items[0].UsedNative {
				t.Fatalf("unexpected native restore result for %s: %+v", bh.Name, restored)
			}

			// Re-index on destination host and verify full discoverability, remapped dir, meta, and turns.
			dstSessions := session.Index(dstCfg)
			session.ApplyMetadata(dstSessions)
			got, ok := findByID(dstSessions, seed.sessionID)
			if !ok {
				t.Fatalf("restored native session %s/%s not discovered by session.Index", bh.Name, seed.sessionID)
			}
			if filepath.Clean(got.Dir) != filepath.Clean(dstProject) {
				t.Fatalf("restored native %s dir mismatch: got %q, want %q", bh.Name, got.Dir, dstProject)
			}
			if got.Name != "Acceptance "+bh.Name || got.Group != "ci-gate" {
				t.Fatalf("restored meta not preserved for %s: name=%q group=%q", bh.Name, got.Name, got.Group)
			}
			gotMeta := meta.Load(got.ID)
			if !strings.Contains(gotMeta.RestoredFrom, seed.sessionID) {
				t.Fatalf("expected restored_from lineage for %s, got %q", bh.Name, gotMeta.RestoredFrom)
			}
			assertSessionTurnsContain(t, bh.Format, got, seed.userText, seed.replyText)

			// Step E: Conflict policy checks (skip, fork, overwrite).
			skipRes, err := backup.Restore(ctx, dstCfg, backup.RestoreOptions{
				From:       backupDir,
				ArchiveRef: fullRes.Filename,
				All:        true,
				RemapDirs:  map[string]string{filepath.Join(srcHome, "work"): filepath.Join(dstHome, "migrated")},
				Conflict:   backup.ConflictSkip,
			})
			if err != nil || skipRes.Skipped != 1 {
				t.Fatalf("conflict=skip for %s failed: %+v err=%v", bh.Name, skipRes, err)
			}

			forkRes, err := backup.Restore(ctx, dstCfg, backup.RestoreOptions{
				From:       backupDir,
				ArchiveRef: fullRes.Filename,
				All:        true,
				RemapDirs:  map[string]string{filepath.Join(srcHome, "work"): filepath.Join(dstHome, "migrated")},
				Conflict:   backup.ConflictFork,
			})
			if err != nil || forkRes.Forked != 1 || forkRes.Items[0].RestoredID == seed.sessionID {
				t.Fatalf("conflict=fork for %s failed: %+v err=%v", bh.Name, forkRes, err)
			}
			afterFork := session.Index(dstCfg)
			if !containsSession(afterFork, forkRes.Items[0].RestoredID) {
				t.Fatalf("forked session %s/%s not indexed", bh.Name, forkRes.Items[0].RestoredID)
			}

			overRes, err := backup.Restore(ctx, dstCfg, backup.RestoreOptions{
				From:       backupDir,
				ArchiveRef: fullRes.Filename,
				All:        true,
				RemapDirs:  map[string]string{filepath.Join(srcHome, "work"): filepath.Join(dstHome, "migrated")},
				Conflict:   backup.ConflictOverwrite,
			})
			if err != nil || overRes.Overwritten != 1 {
				t.Fatalf("conflict=overwrite for %s failed: %+v err=%v", bh.Name, overRes, err)
			}

			// Step F: Canonical-only (--no-native) restore into a clean third host.
			canonHome := t.TempDir()
			canonProject := filepath.Join(canonHome, "canon-proj")
			if err := os.MkdirAll(canonProject, 0o700); err != nil {
				t.Fatal(err)
			}
			t.Setenv("HOME", canonHome)
			t.Setenv("USERPROFILE", canonHome)
			t.Setenv("XDG_STATE_HOME", filepath.Join(canonHome, "state"))
			t.Setenv("XDG_CONFIG_HOME", filepath.Join(canonHome, "config"))
			canonCfg := isolatedHarnessConfig(canonHome)

			cRestored, err := backup.Restore(ctx, canonCfg, backup.RestoreOptions{
				From:        backupDir,
				ArchiveRef:  canonRes.Filename,
				All:         true,
				DirOverride: canonProject,
				AllowLoss:   true,
			})
			if err != nil || cRestored.Restored != 1 || cRestored.Errors != 0 || cRestored.Items[0].UsedNative {
				t.Fatalf("canonical-only restore for %s failed: %+v err=%v", bh.Name, cRestored, err)
			}
			cSessions := session.Index(canonCfg)
			cGot, ok := findByID(cSessions, cRestored.Items[0].RestoredID)
			if !ok {
				t.Fatalf("canonical-restored session %s/%s not indexed", bh.Name, cRestored.Items[0].RestoredID)
			}
			assertSessionTurnsContain(t, bh.Format, cGot, seed.userText, seed.replyText)

			// Step G: Cross-harness restore into another built-in harness.
			crossTarget := "claude"
			if bh.Format == "claude" {
				crossTarget = "omp"
			}
			xRestored, err := backup.Restore(ctx, canonCfg, backup.RestoreOptions{
				From:          backupDir,
				ArchiveRef:    fullRes.Filename,
				All:           true,
				TargetHarness: crossTarget,
				DirOverride:   canonProject,
				AllowLoss:     true,
				Conflict:      backup.ConflictFork,
			})
			if err != nil || (xRestored.Restored+xRestored.Forked) != 1 || xRestored.Errors != 0 {
				t.Fatalf("cross-harness restore %s -> %s failed: %+v err=%v", bh.Name, crossTarget, xRestored, err)
			}
			xSessions := session.Index(canonCfg)
			xGot, ok := findByID(xSessions, xRestored.Items[0].RestoredID)
			if !ok {
				t.Fatalf("cross-harness restored session %s -> %s (%s) not indexed", bh.Name, crossTarget, xRestored.Items[0].RestoredID)
			}
			assertSessionTurnsContain(t, crossTarget, xGot, seed.userText, seed.replyText)
		})
	}
}

func containsSession(sessions []session.Session, id string) bool {
	_, ok := findByID(sessions, id)
	return ok
}

func findByID(sessions []session.Session, id string) (session.Session, bool) {
	for _, s := range sessions {
		if s.ID == id {
			return s, true
		}
	}
	return session.Session{}, false
}

func assertSessionTurnsContain(t *testing.T, format string, s session.Session, wantUser, wantReply string) {
	t.Helper()
	var texts []string
	if format == "opencode" {
		turns, _ := session.OpenCodeTurns(s.Database, s.ID, s.Isolated, 0)
		for _, turn := range turns {
			texts = append(texts, turn.Role+":"+turn.Text)
		}
	} else {
		turns, _ := session.Turns(format, s.File, 0)
		for _, turn := range turns {
			texts = append(texts, turn.Role+":"+turn.Text)
		}
	}
	joined := strings.Join(texts, "\n")
	if !strings.Contains(joined, wantUser) || !strings.Contains(joined, wantReply) {
		t.Fatalf("%s session %s turns missing expected content (want user=%q reply=%q); got:\n%s", format, s.ID, wantUser, wantReply, joined)
	}
}

// --- Seed fixture builders for all 7 built-in harnesses ---

func seedCanonicalForHarness(t *testing.T, home, projectDir, format string) acceptanceSeed {
	t.Helper()
	id := uuid.NewString()
	if format == "opencode" {
		id = "ses_" + strings.ReplaceAll(id, "-", "")
	}
	now := time.Now().UTC().Truncate(time.Second)
	seed := acceptanceSeed{
		sessionID: id,
		title:     "Seed " + format + " backup session",
		model:     "test-model-" + format,
		userText:  "Inspect backup schema for " + format,
		replyText: "Verified backup round-trip for " + format,
		toolName:  "read_file",
		toolOut:   "schema_version=1",
	}
	cfg := isolatedHarnessConfig(home)
	var target config.Harness
	for _, h := range cfg.Harnesses {
		if h.Format == format {
			target = h
			break
		}
	}
	conv := convert.Conversation{
		Source: session.Session{
			Details: session.Details{
				ID:      id,
				Harness: target.Name,
				Dir:     projectDir,
				Title:   seed.title,
				Model:   seed.model,
				InTok:   120,
				OutTok:  45,
				Last:    now,
			},
			Format:  format,
			Created: now,
		},
		Messages: []convert.Message{
			{
				Role:  "user",
				Time:  now,
				Parts: []convert.Part{{Kind: "text", Text: seed.userText}},
			},
			{
				Role:  "assistant",
				Model: seed.model,
				Time:  now.Add(time.Second),
				Parts: []convert.Part{
					{Kind: "text", Text: "Reading file now."},
					{Kind: "call", ID: "call_" + format + "_1", Name: seed.toolName, Arguments: json.RawMessage(`{"path":"schema.go"}`)},
				},
			},
			{
				Role:   "tool",
				CallID: "call_" + format + "_1",
				Tool:   seed.toolName,
				Time:   now.Add(2 * time.Second),
				Parts:  []convert.Part{{Kind: "text", Text: seed.toolOut}},
			},
			{
				Role:  "assistant",
				Model: seed.model,
				Time:  now.Add(3 * time.Second),
				Parts: []convert.Part{{Kind: "text", Text: seed.replyText}},
			},
		},
	}
	res, err := convert.WriteWithID(conv, target, id, true)
	if err != nil {
		t.Fatalf("seed %s fixture via convert.WriteWithID: %v", format, err)
	}
	seed.sessionID = res.ID
	return seed
}

func seedClaudeFixture(t *testing.T, home, projectDir string) acceptanceSeed {
	return seedCanonicalForHarness(t, home, projectDir, "claude")
}

func seedCodexFixture(t *testing.T, home, projectDir string) acceptanceSeed {
	return seedCanonicalForHarness(t, home, projectDir, "codex")
}

func seedPiFixture(t *testing.T, home, projectDir string) acceptanceSeed {
	return seedCanonicalForHarness(t, home, projectDir, "pi")
}

func seedOMPFixture(t *testing.T, home, projectDir string) acceptanceSeed {
	return seedCanonicalForHarness(t, home, projectDir, "omp")
}

func seedOpenCodeFixture(t *testing.T, home, projectDir string) acceptanceSeed {
	return seedCanonicalForHarness(t, home, projectDir, "opencode")
}

func seedGrokFixture(t *testing.T, home, projectDir string) acceptanceSeed {
	return seedCanonicalForHarness(t, home, projectDir, "grok")
}

func seedAntigravityFixture(t *testing.T, home, projectDir string) acceptanceSeed {
	return seedCanonicalForHarness(t, home, projectDir, "antigravity")
}

// Verify that our acceptance fixture helper writes realistic data for opencode
// and grok including tool payloads (not just plain text).
func TestOpenCodeAndGrokPreserveToolPayloads(t *testing.T) {
	for _, format := range []string{"opencode", "grok"} {
		t.Run(format, func(t *testing.T) {
			home := t.TempDir()
			proj := filepath.Join(home, "proj")
			if err := os.MkdirAll(proj, 0o700); err != nil {
				t.Fatal(err)
			}
			t.Setenv("HOME", home)
			t.Setenv("USERPROFILE", home)
			t.Setenv("XDG_STATE_HOME", filepath.Join(home, "state"))

			seed := seedCanonicalForHarness(t, home, proj, format)
			cfg := isolatedHarnessConfig(home)
			sessions := session.Index(cfg)
			s, ok := findByID(sessions, seed.sessionID)
			if !ok {
				t.Fatalf("seeded %s session %s not indexed", format, seed.sessionID)
			}
			var h config.Harness
			for _, item := range cfg.Harnesses {
				if item.Format == format {
					h = item
					break
				}
			}
			rec, err := backup.ExportSession(cfg, h, s, backup.ExportOptions{IncludeNative: true})
			if err != nil {
				t.Fatalf("ExportSession %s: %v", format, err)
			}
			var sawCall, sawResult bool
			for _, m := range rec.Messages {
				for _, p := range m.Parts {
					if p.Kind == "call" && p.Name == seed.toolName {
						sawCall = true
					}
					if m.Role == "tool" && strings.Contains(p.Text, seed.toolOut) {
						sawResult = true
					}
				}
			}
			if !sawCall || !sawResult {
				t.Fatalf("%s export dropped tool call/result (sawCall=%v sawResult=%v): %+v", format, sawCall, sawResult, rec.Messages)
			}
		})
	}
}

func init() {
	// Ensure fmt import stays used if needed by future fixture helpers.
	_ = fmt.Sprintf
}
