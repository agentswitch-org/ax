//go:build darwin || linux

package broker

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/axdir"
	"github.com/agentswitch-org/ax/internal/live"
	"github.com/google/uuid"
)

func TestCompareSupervisorMeta(t *testing.T) {
	installed := SupervisorMeta{
		Protocol:     SupervisorProtocol,
		Version:      "v0.2.0",
		Commit:       "bbbbbbbbbbbb",
		Distribution: "release",
		BinarySHA256: strings.Repeat("b", 64),
		Capabilities: []string{CapGuardedStop},
	}

	if ev, st, _ := CompareSupervisorMeta(nil, installed); ev != EvidenceUnknown || st != VersionUnknown {
		t.Fatalf("nil metadata: got %q/%q, want unknown/unknown", ev, st)
	}
	if ev, st, _ := CompareSupervisorMeta(&SupervisorMeta{Protocol: 0, Version: "v0.1.0"}, installed); ev != EvidenceUnknown || st != VersionUnknown {
		t.Fatalf("protocol 0 metadata: got %q/%q, want unknown/unknown", ev, st)
	}

	same := installed
	if ev, st, _ := CompareSupervisorMeta(&same, installed); ev != EvidenceAttested || st != VersionCurrent {
		t.Fatalf("exact match: got %q/%q, want attested/current", ev, st)
	}

	older := installed
	older.Version = "v0.1.0"
	older.Commit = "aaaaaaaaaaaa"
	older.BinarySHA256 = strings.Repeat("a", 64)
	if ev, st, _ := CompareSupervisorMeta(&older, installed); ev != EvidenceAttested || st != VersionOutdated {
		t.Fatalf("older semver: got %q/%q, want attested/outdated", ev, st)
	}

	newer := installed
	newer.Version = "v0.3.0"
	newer.Commit = "cccccccccccc"
	newer.BinarySHA256 = strings.Repeat("c", 64)
	if ev, st, _ := CompareSupervisorMeta(&newer, installed); ev != EvidenceAttested || st != VersionAhead {
		t.Fatalf("newer semver: got %q/%q, want attested/ahead", ev, st)
	}

	diffDigest := installed
	diffDigest.BinarySHA256 = strings.Repeat("d", 64)
	if ev, st, _ := CompareSupervisorMeta(&diffDigest, installed); ev != EvidenceAttested || st != VersionDifferent {
		t.Fatalf("different digest: got %q/%q, want attested/different", ev, st)
	}

	devInstalled := SupervisorMeta{Protocol: 1, Version: "dev", Commit: "111111111111", Distribution: "source"}
	devRunning := devInstalled
	// Without a binary digest, dev builds must not be guessed identical.
	if ev, st, _ := CompareSupervisorMeta(&devRunning, devInstalled); ev != EvidenceAttested || st != VersionDifferent {
		t.Fatalf("dev without digest: got %q/%q, want attested/different", ev, st)
	}
	devInstalled.BinarySHA256 = strings.Repeat("e", 64)
	devRunning.BinarySHA256 = strings.Repeat("e", 64)
	if ev, st, _ := CompareSupervisorMeta(&devRunning, devInstalled); ev != EvidenceAttested || st != VersionCurrent {
		t.Fatalf("dev with same digest: got %q/%q, want attested/current", ev, st)
	}

	// Source git-describe ordering: commits after a tag are NEWER than the base tag.
	tagMeta := SupervisorMeta{Protocol: 1, Version: "v0.10.5", Commit: "0000000", Distribution: "release", BinarySHA256: strings.Repeat("0", 64)}
	postTag289 := SupervisorMeta{Protocol: 1, Version: "v0.10.5-289-gba3d2d2", Commit: "ba3d2d2", Distribution: "source", BinarySHA256: strings.Repeat("1", 64)}
	postTag478 := SupervisorMeta{Protocol: 1, Version: "v0.10.5-478-gbf398ff9", Commit: "bf398ff9", Distribution: "source", BinarySHA256: strings.Repeat("2", 64)}
	if ev, st, _ := CompareSupervisorMeta(&tagMeta, postTag478); ev != EvidenceAttested || st != VersionOutdated {
		t.Fatalf("v0.10.5 -> v0.10.5-478-g...: got %q/%q, want attested/outdated", ev, st)
	}
	if ev, st, _ := CompareSupervisorMeta(&postTag478, tagMeta); ev != EvidenceAttested || st != VersionAhead {
		t.Fatalf("v0.10.5-478-g... -> v0.10.5: got %q/%q, want attested/ahead (refuse downgrade)", ev, st)
	}
	if ev, st, _ := CompareSupervisorMeta(&postTag289, postTag478); ev != EvidenceAttested || st != VersionOutdated {
		t.Fatalf("v0.10.5-289 -> v0.10.5-478: got %q/%q, want attested/outdated", ev, st)
	}
	if ev, st, _ := CompareSupervisorMeta(&postTag478, postTag289); ev != EvidenceAttested || st != VersionAhead {
		t.Fatalf("v0.10.5-478 -> v0.10.5-289: got %q/%q, want attested/ahead (refuse downgrade)", ev, st)
	}
}

func TestSupervisorPublishesAttestedMetadataAndPeerPID(t *testing.T) {
	spec := isolate(t)
	info := start(t, spec)
	if info.Supervisor == nil {
		t.Fatal("expected attested SupervisorMeta on new supervisor")
	}
	if info.Supervisor.Protocol != SupervisorProtocol || !info.Supervisor.HasCapability(CapGuardedStop) {
		t.Fatalf("unexpected SupervisorMeta: %+v", info.Supervisor)
	}
	if info.Supervisor.BinarySHA256 == "" {
		t.Fatalf("expected non-empty BinarySHA256 on SupervisorMeta: %+v", info.Supervisor)
	}
	if info.SupervisorPID <= 1 || info.SupervisorPID == info.PID {
		t.Fatalf("expected distinct supervisor PID, got sup=%d child=%d", info.SupervisorPID, info.PID)
	}
	looked, ok := Lookup(info.ID)
	if !ok || looked.Supervisor == nil || looked.SupervisorPID != info.SupervisorPID || looked.Supervisor.BinarySHA256 != info.Supervisor.BinarySHA256 {
		t.Fatalf("Lookup metadata mismatch: %+v vs %+v", looked, info)
	}
	if ev, st, _ := CompareSupervisorMeta(looked.Supervisor, CurrentSupervisorMeta()); ev != EvidenceAttested || st != VersionCurrent {
		t.Fatalf("self supervisor comparison: got %q/%q, want attested/current", ev, st)
	}
}

func TestLegacySupervisorUnknownMetadataAndRefusesStopForUpgrade(t *testing.T) {
	spec := isolate(t)
	dir, err := runtimeDir(true)
	if err != nil {
		t.Fatal(err)
	}
	runID := strings.Repeat("a", 32)
	sockPath := filepath.Join(dir, runID+".sock")
	l, err := net.ListenUnix("unix", &net.UnixAddr{Name: sockPath, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		l.Close()
		_ = os.Remove(sockPath)
	})

	var sawUnconditionalStop atomic.Bool
	go func() {
		for {
			c, err := l.AcceptUnix()
			if err != nil {
				return
			}
			go func(conn *net.UnixConn) {
				defer conn.Close()
				var req request
				if readMessage(conn, &req) != nil {
					return
				}
				// Legacy supervisor payload omits Supervisor and SupervisorPID.
				legacyInfo := map[string]any{
					"ID":             spec.ID,
					"LaunchID":       spec.ID,
					"RunID":          runID,
					"Harness":        "claude",
					"Format":         "claude",
					"Dir":            spec.Dir,
					"NativeVerified": true,
					"PID":            os.Getpid(),
					"Started":        time.Now().UTC(),
				}
				switch req.Op {
				case "info":
					_ = writeMessage(conn, map[string]any{"Info": legacyInfo})
				case "stop":
					sawUnconditionalStop.Store(true)
					_ = writeMessage(conn, map[string]any{"Info": legacyInfo})
				default:
					_ = writeMessage(conn, map[string]any{"Info": legacyInfo, "Error": "unknown AgentSwitch PTY request"})
				}
			}(c)
		}
	}()

	got, ok := Lookup(spec.ID)
	if !ok {
		t.Fatal("Lookup did not discover legacy mock supervisor")
	}
	if got.Supervisor != nil {
		t.Fatalf("legacy supervisor must not synthesize metadata: %+v", got.Supervisor)
	}
	if got.SupervisorPID != os.Getpid() {
		t.Fatalf("expected kernel-authenticated SupervisorPID=%d, got %d", os.Getpid(), got.SupervisorPID)
	}
	if ev, st, _ := CompareSupervisorMeta(got.Supervisor, CurrentSupervisorMeta()); ev != EvidenceUnknown || st != VersionUnknown {
		t.Fatalf("legacy compare: got %q/%q, want unknown/unknown", ev, st)
	}
	if err := StopForUpgrade(t.Context(), got, 0); !errors.Is(err, ErrNotReady) {
		t.Fatalf("legacy StopForUpgrade err=%v, want ErrNotReady", err)
	}
	if err := StopForPermissions(t.Context(), got, 0); !errors.Is(err, ErrNotReady) {
		t.Fatalf("legacy StopForPermissions err=%v, want ErrNotReady", err)
	}
	if sawUnconditionalStop.Load() {
		t.Fatal("guarded stop must never fall back to unconditional stop")
	}

	// Legacy OMP supervisor lacking stop_omp_ready also fails closed with ErrNotReady.
	legacyOMP := got
	legacyOMP.Format = "omp"
	if err := StopLegacyOMPForUpgrade(t.Context(), legacyOMP, 0); !errors.Is(err, ErrNotReady) {
		t.Fatalf("legacy StopLegacyOMPForUpgrade without op err=%v, want ErrNotReady", err)
	}
	if sawUnconditionalStop.Load() {
		t.Fatal("StopLegacyOMPForUpgrade must never fall back to unconditional stop")
	}
}

func TestPermissionStopCompetingViewer(t *testing.T) {
	ctx := t.Context()
	info, _ := startReadyHarness(t, "raw-bp", "")
	a, b := open(t, info), open(t, info)
	until(t, a, "READY")
	until(t, b, "READY")
	before, err := Readiness(ctx, info.ID, info.RunID)
	if err != nil || !before.PTYReady() || before.UnsubmittedDraft {
		t.Fatalf("not ready: %+v %v", before, err)
	}
	wrong := info
	wrong.PID++
	if err := StopForPermissions(ctx, wrong, before.InputSeq); !errors.Is(err, errStale) {
		t.Fatalf("stale PID: %v", err)
	}
	wrong = info
	wrong.ID = uuid.NewString()
	if err := StopForPermissions(ctx, wrong, before.InputSeq); !errors.Is(err, errStale) {
		t.Fatalf("stale Session: %v", err)
	}
	if _, err := b.Write([]byte("new turn\r")); err != nil {
		t.Fatal(err)
	}
	if err := StopForPermissions(ctx, info, before.InputSeq); !errors.Is(err, ErrNotReady) || !strings.Contains(err.Error(), "concurrent input") {
		t.Fatalf("submitted input after preflight: %v", err)
	}
	if _, err := a.Write([]byte("private")); err != nil {
		t.Fatal(err)
	}
	draft, err := Readiness(ctx, info.ID, info.RunID)
	if err != nil || !draft.UnsubmittedDraft {
		t.Fatalf("draft: %+v %v", draft, err)
	}
	if err := StopForPermissions(ctx, info, draft.InputSeq); !errors.Is(err, ErrNotReady) || !strings.Contains(err.Error(), "draft") {
		t.Fatalf("current sequence with draft: %v", err)
	}
	if _, err := a.Write([]byte("\r")); err != nil {
		t.Fatal(err)
	}
	clean, err := Readiness(ctx, info.ID, info.RunID)
	if err != nil || clean.UnsubmittedDraft || clean.Info.PID != info.PID {
		t.Fatalf("run changed after refusal: %+v %v", clean, err)
	}
	if err := StopForPermissions(ctx, info, clean.InputSeq); err != nil {
		t.Fatalf("guarded permission stop: %v", err)
	}
	if _, ok := Lookup(info.ID); ok {
		t.Fatal("successful stop left the old run live")
	}
}

func TestUpgradeHoldsClaimForSurvivingWorker(t *testing.T) {
	spec := isolate(t)
	// The wrapper exits immediately. The worker records TERM, ignores HUP
	// from terminal teardown and waits for the test to let it finish.
	spec.Argv = []string{"/bin/sh", "-c", `
		stty raw -echo
		trap 'exit 0' TERM
		(
			trap '' HUP
			trap 'echo received > term' TERM
			printf '\033[?2004hREADY'
			for i in 1 2 3 4 5 6 7 8 9 10; do
				if test -f finish; then echo complete > done; exit 0; fi
				sleep 1
			done
		) &
		wait`}
	info := start(t, spec)
	finish := func() { _ = os.WriteFile(filepath.Join(spec.Dir, "finish"), nil, 0600) }
	t.Cleanup(finish)
	until(t, open(t, info), "READY")
	if err := StopForUpgrade(t.Context(), info, 0); !errors.Is(err, ErrStopNotExited) {
		t.Fatalf("leader exit falsely confirmed whole-group exit: %v", err)
	}
	if _, err := os.Stat(filepath.Join(spec.Dir, "term")); err != nil {
		t.Fatalf("worker did not receive SIGTERM: %v", err)
	}
	if release, err := live.Claim(info.ID); !errors.Is(err, axdir.ErrLocked) {
		if err == nil {
			release()
		}
		t.Fatalf("lost claim while worker was active: %v", err)
	}
	finish()
	eventually(t, func() bool {
		_, err := os.Stat(filepath.Join(spec.Dir, "done"))
		return err == nil
	})
	eventually(t, func() bool {
		release, err := live.Claim(info.ID)
		if err != nil {
			return false
		}
		release()
		return true
	})
}

func TestStopForUpgradeAtomicGuards(t *testing.T) {
	ctx := t.Context()

	t.Run("cooked PTY refused before stop", func(t *testing.T) {
		info, _ := startReadyHarness(t, "cooked", "")
		until(t, open(t, info), "cooked-ready")
		if err := StopForPermissions(ctx, info, 0); !errors.Is(err, ErrNotReady) {
			t.Fatalf("cooked permission stop err=%v, want ErrNotReady", err)
		}
		if err := StopForUpgrade(ctx, info, 0); !errors.Is(err, ErrNotReady) {
			t.Fatalf("cooked StopForUpgrade err=%v, want ErrNotReady", err)
		}
		if cur, ok := Lookup(info.ID); !ok || cur.RunID != info.RunID {
			t.Fatalf("cooked supervisor was stopped despite refusal: %+v", cur)
		}
	})

	t.Run("draft, concurrent input, wrong PID, switched conversation, then clean stop", func(t *testing.T) {
		info, _ := startReadyHarness(t, "raw-bp", "omp")
		if err := live.StartOMP(info.ID, info.PID); err != nil {
			t.Fatal(err)
		}
		report := func(id string) {
			t.Helper()
			if err := axdir.WriteFileAtomic(routePath(info.PID), []byte(info.ID+"\t"+id), 0600); err != nil {
				t.Fatal(err)
			}
		}
		report(info.ID)
		until(t, open(t, info), "READY")

		// Wrong PID must be refused.
		wrongPID := info
		wrongPID.PID = info.PID + 1
		if err := StopForUpgrade(ctx, wrongPID, 0); err == nil {
			t.Fatal("expected wrong PID to be refused")
		}

		// Draft must be refused.
		if err := Send(ctx, info.ID, info.RunID, "unsent", false, false); err != nil {
			t.Fatal(err)
		}
		if err := StopForUpgrade(ctx, info, 1); !errors.Is(err, ErrNotReady) || !strings.Contains(err.Error(), "draft") {
			t.Fatalf("draft refusal err=%v, want ErrNotReady(draft)", err)
		}

		// Clear draft with Enter (InputSeq -> 2); stale InputSeq=1 must be refused.
		if err := Send(ctx, info.ID, info.RunID, "", true, false); err != nil {
			t.Fatal(err)
		}
		if err := StopForUpgrade(ctx, info, 1); !errors.Is(err, ErrNotReady) || !strings.Contains(err.Error(), "concurrent input") {
			t.Fatalf("stale seq refusal err=%v, want ErrNotReady(concurrent input)", err)
		}

		// Switched conversation must be refused.
		switchedID := uuid.NewString()
		report(switchedID)
		if err := StopForUpgrade(ctx, info, 2); err == nil {
			t.Fatal("expected switched conversation to be refused")
		}
		// Even addressing the switched ID must be refused because switched=true / LaunchID mismatch.
		switchedInfo := info
		switchedInfo.ID = switchedID
		if err := StopForUpgrade(ctx, switchedInfo, 2); err == nil {
			t.Fatal("expected switched ID stop to be refused")
		}

		// Clean stop on non-switched fresh ready harness succeeds.
		clean, _ := startReadyHarness(t, "raw-bp", "")
		until(t, open(t, clean), "READY")
		if err := StopForUpgrade(ctx, clean, 0); err != nil {
			t.Fatalf("clean StopForUpgrade failed: %v", err)
		}
		eventually(t, func() bool {
			_, ok := Lookup(clean.ID)
			return !ok
		})
	})

	t.Run("non-OMP ignoring SIGTERM also fails closed without SIGKILL", func(t *testing.T) {
		spec := isolate(t)
		spec.Harness = "fixture"
		spec.Format = ""
		spec.Argv = []string{"/bin/sh", "-c", `trap '' TERM; stty raw -echo; printf '\033[?2004hREADY'; while :; do sleep 1; done`}
		info := start(t, spec)
		until(t, open(t, info), "READY")

		err := StopForUpgrade(ctx, info, 0)
		if !errors.Is(err, ErrStopNotExited) {
			t.Fatalf("expected ErrStopNotExited for SIGTERM-ignoring non-OMP, got %v", err)
		}
		if cur, ok := Lookup(info.ID); !ok || cur.RunID != info.RunID || cur.PID != info.PID {
			t.Fatalf("non-OMP process must remain intact on ErrStopNotExited (no SIGKILL), got %+v ok=%v", cur, ok)
		}
	})

	t.Run("OMP ignoring SIGTERM fails closed without SIGKILL", func(t *testing.T) {
		spec := isolate(t)
		spec.Harness = "omp"
		spec.Format = "omp"
		spec.Argv = []string{"/bin/sh", "-c", `trap '' TERM; stty raw -echo; printf '\033[?2004hREADY'; while :; do sleep 1; done`}
		info := start(t, spec)
		if err := live.StartOMP(info.ID, info.PID); err != nil {
			t.Fatal(err)
		}
		if err := axdir.WriteFileAtomic(routePath(info.PID), []byte(info.ID+"\t"+info.ID), 0600); err != nil {
			t.Fatal(err)
		}
		until(t, open(t, info), "READY")

		err := StopForUpgrade(ctx, info, 0)
		if !errors.Is(err, ErrStopNotExited) {
			t.Fatalf("expected ErrStopNotExited for SIGTERM-ignoring OMP, got %v", err)
		}
		if cur, ok := Lookup(info.ID); !ok || cur.RunID != info.RunID || cur.PID != info.PID {
			t.Fatalf("OMP process must remain intact on ErrStopNotExited, got %+v ok=%v", cur, ok)
		}
	})

	t.Run("dropped connection after stop_upgrade returns ErrStopUnknown", func(t *testing.T) {
		spec := isolate(t)
		dir, err := runtimeDir(true)
		if err != nil {
			t.Fatal(err)
		}
		runID := strings.Repeat("b", 32)
		sockPath := filepath.Join(dir, runID+".sock")
		l, err := net.ListenUnix("unix", &net.UnixAddr{Name: sockPath, Net: "unix"})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			l.Close()
			_ = os.Remove(sockPath)
		})
		go func() {
			for {
				c, err := l.AcceptUnix()
				if err != nil {
					return
				}
				var req request
				_ = readMessage(c, &req)
				// Drop connection without replying after receiving stop_upgrade.
				c.Close()
			}
		}()

		err = StopForUpgrade(ctx, Info{ID: spec.ID, RunID: runID, PID: os.Getpid()}, 0)
		if !errors.Is(err, ErrStopUnknown) || !errors.Is(err, ErrDeliveryUnknown) {
			t.Fatalf("expected ErrStopUnknown/ErrDeliveryUnknown, got %v", err)
		}
		err = StopLegacyOMPForUpgrade(ctx, Info{ID: spec.ID, RunID: runID, Format: "omp", PID: os.Getpid()}, 0)
		if !errors.Is(err, ErrStopUnknown) || !errors.Is(err, ErrDeliveryUnknown) {
			t.Fatalf("expected ErrStopUnknown for dropped stop_omp_ready, got %v", err)
		}
	})

	t.Run("malformed empty ack without Stopped=true returns ErrStopUnknown", func(t *testing.T) {
		spec := isolate(t)
		dir, err := runtimeDir(true)
		if err != nil {
			t.Fatal(err)
		}
		runID := strings.Repeat("c", 32)
		sockPath := filepath.Join(dir, runID+".sock")
		l, err := net.ListenUnix("unix", &net.UnixAddr{Name: sockPath, Net: "unix"})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			l.Close()
			_ = os.Remove(sockPath)
		})
		go func() {
			c, err := l.AcceptUnix()
			if err != nil {
				return
			}
			defer c.Close()
			var req request
			if readMessage(c, &req) != nil {
				return
			}
			b, _ := json.Marshal(reply{Info: Info{ID: spec.ID, RunID: runID}})
			_ = writeFrame(c, b)
		}()

		err = StopForUpgrade(context.Background(), Info{ID: spec.ID, RunID: runID, PID: os.Getpid()}, 0)
		if !errors.Is(err, ErrStopUnknown) {
			t.Fatalf("expected ErrStopUnknown when Stopped=false, got %v", err)
		}
	})
}
