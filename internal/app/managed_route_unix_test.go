//go:build darwin || linux

package app

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/axdir"
	"github.com/agentswitch-org/ax/internal/broker"
	"github.com/agentswitch-org/ax/internal/live"
	"github.com/creack/pty"
	"github.com/google/uuid"
)

func TestManagedCommandsRouteExactIDs(t *testing.T) {
	home := isolate(t)
	writeAppCfg(t, "offline=true\nauto_stores=false\nmux='none'\n")
	t.Setenv("GORACE", "atexit_sleep_ms=0")
	t.Setenv("AX_OMP_RESUME_FILE", "")
	start := func(harness string) broker.Info {
		t.Helper()
		info, err := broker.Start(t.Context(), broker.Spec{ID: uuid.NewString(), Harness: harness, Dir: home, Env: os.Environ(),
			Argv: []string{"/bin/sh", "-c", `while read -r msg; do echo "received:$msg"; done`}})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			for _, current := range broker.List() {
				if current.RunID == info.RunID {
					_ = broker.Stop(context.Background(), current.ID, info.RunID)
				}
			}
		})
		return info
	}
	target := start("fixture")
	// Only probing this unrelated supervisor can observe its native /new.
	// An inventory scan will publish the new ID, even from a child process.
	other := start("omp")
	if err := live.StartOMP(other.ID, other.PID); err != nil {
		t.Fatal(err)
	}
	next := uuid.NewString()
	if err := os.WriteFile(filepath.Join(axdir.State("omp-tui"), fmt.Sprint(other.PID)), []byte(other.ID+"\t"+next), 0600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	client := func(action, id string) *exec.Cmd {
		c := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestManagedPickerClient$")
		c.Env = append(os.Environ(), "AX_TEST_PICKER_ACTION="+action, "AX_TEST_PICKER_SESSION="+id)
		return c
	}
	if out, err := client("send", target.ID).CombinedOutput(); err != nil {
		t.Fatalf("send: %v: %s", err, out)
	}
	cmd := client("attach", target.ID)
	tty, err := pty.Start(cmd)
	if err != nil {
		t.Fatal(err)
	}
	defer tty.Close()
	var out strings.Builder
	var buf [4096]byte
	for !strings.Contains(out.String(), "received:probe") {
		n, err := tty.Read(buf[:])
		out.Write(buf[:n])
		if err != nil {
			t.Fatalf("attach: %v: %s", err, out.String())
		}
	}
	_, _ = tty.Write([]byte{0x1d})
	_, _ = io.Copy(io.Discard, tty)
	if err := cmd.Wait(); err != nil {
		t.Fatal(err)
	}
	if _, observed := broker.LookupRouted(next); observed {
		t.Fatal("exact send or attach scanned unrelated supervisors")
	}
	if out, err := client("send", target.ID[:12]).CombinedOutput(); err != nil {
		t.Fatalf("prefix send: %v: %s", err, out)
	}
	if got, ok := broker.LookupRouted(next); !ok || got.RunID != other.RunID {
		t.Fatal("prefix resolution did not discover the switched owner")
	}
	if out, err := client("send", "%99").CombinedOutput(); err == nil || !bytes.Contains(out, []byte("refusing raw pane")) {
		t.Fatalf("raw send: %v: %s", err, out)
	}
	pinned := client("attach", next)
	pinned.Env = append(pinned.Env, "AX_SESSION_ID="+next, "AX_OMP_RESUME_FILE="+filepath.Join(home, "wrong.jsonl"))
	if out, err := pinned.CombinedOutput(); err == nil || !bytes.Contains(out, []byte("changed before resume")) {
		t.Fatalf("lost omp transcript guard: %v: %s", err, out)
	}
}
