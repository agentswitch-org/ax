package backup_test

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/agentswitch-org/ax/internal/adapter"
	"github.com/agentswitch-org/ax/internal/axdir"
	"github.com/agentswitch-org/ax/internal/backup"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/harness"
)

// TestExternalAdapterBackupAndRestoreEndToEnd compiles adapters/ax-adapter-sample,
// validates it with adapter.Check (including export/import conformance), and
// runs a full backup.Create -> backup.Verify -> backup.Restore round-trip
// through the external JSON-RPC harness adapter protocol.
func TestExternalAdapterBackupAndRestoreEndToEnd(t *testing.T) {
	tmp := t.TempDir()
	bin := filepath.Join(tmp, "ax-adapter-sample")
	if runtime.GOOS == "windows" {
		bin += ".exe"
	}
	cmd := exec.Command("go", "build", "-o", bin, "../../adapters/ax-adapter-sample")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build ax-adapter-sample: %v\n%s", err, string(out))
	}

	ctx := context.Background()
	checkRes, err := adapter.Check(ctx, adapter.Spec{Name: "sample", Exec: []string{bin}})
	if err != nil {
		t.Fatalf("adapter.Check failed: %v", err)
	}
	if len(checkRes.Checks) == 0 {
		t.Fatal("expected adapter.Check to report checks")
	}

	home := t.TempDir()
	bakDir := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("XDG_STATE_HOME", filepath.Join(home, "state"))

	cfg := config.Config{
		Adapters: []config.Adapter{{
			Name: "sample",
			Kind: adapter.KindHarness,
			Exec: []string{bin},
		}},
		Harnesses: []config.Harness{{
			Name:   "sample",
			Format: "adapter:sample",
		}},
		Backups: []config.BackupLocation{{
			Name: "lab",
			URI:  bakDir,
		}},
	}
	harness.SetConfiguredAdapters(cfg.Adapters)
	t.Cleanup(func() {
		harness.ClearConfiguredAdapters()
		adapter.CloseAll()
	})

	created, err := backup.Create(ctx, cfg, backup.CreateOptions{
		Target:    "lab",
		Harnesses: []string{"sample"},
	})
	if err != nil {
		t.Fatalf("backup.Create via external adapter: %v", err)
	}
	if created.SessionCount != 1 {
		t.Fatalf("expected 1 external adapter session backed up, got %d (warnings=%v)", created.SessionCount, created.Warnings)
	}

	vr, _, err := backup.Verify(ctx, cfg, created.Filename, "lab", nil)
	if err != nil || !vr.OK || vr.Verified != 1 {
		t.Fatalf("backup.Verify external adapter archive failed: %+v err=%v", vr, err)
	}

	dstDir := filepath.Join(home, "restored-sample")
	if err := os.MkdirAll(dstDir, 0o700); err != nil {
		t.Fatal(err)
	}
	restored, err := backup.Restore(ctx, cfg, backup.RestoreOptions{
		From:        "lab",
		ArchiveRef:  created.Filename,
		All:         true,
		DirOverride: dstDir,
		Conflict:    backup.ConflictFork,
	})
	if err != nil {
		t.Fatalf("backup.Restore via external adapter: %v", err)
	}
	if restored.Forked != 1 || restored.Errors != 0 {
		t.Fatalf("unexpected external adapter restore result: %+v", restored)
	}

	// AX metadata is separate from the adapter's already committed import.
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	if err := os.WriteFile(filepath.Join(axdir.State(), "meta"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	partial, err := backup.Restore(ctx, cfg, backup.RestoreOptions{
		From: "lab", ArchiveRef: created.Filename, All: true,
		DirOverride: dstDir, Conflict: backup.ConflictFork,
	})
	if err != nil || partial.Errors != 1 || !partial.Written {
		t.Fatalf("adapter publication lost on metadata error: %+v, %v", partial, err)
	}
}
