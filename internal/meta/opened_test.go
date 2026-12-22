package meta

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/axdir"
)

func TestOpenedSurvivesMetadataEdits(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	at := time.Now().Add(-2 * time.Hour).UTC()
	if !OpenedAt("chat").IsZero() {
		t.Fatal("unrecorded opening must be unknown")
	}
	if err := SaveOpened("chat", at); err != nil {
		t.Fatal(err)
	}
	if err := SetArchived("chat", true, ""); err != nil {
		t.Fatal(err)
	}
	if got := OpenedAt("chat"); !got.Equal(at) {
		t.Fatalf("opening changed: %v", got)
	}
	if !OpenedAt("remote/chat").IsZero() {
		t.Fatal("remote session inherited local opening")
	}
}

func TestOpenedRollbackPreservesOriginalBytes(t *testing.T) {
	for _, before := range [][]byte{nil, {}, []byte("unknown timestamp\n"), []byte("2026-01-01T00:00:00Z\n")} {
		t.Run(string(before), func(t *testing.T) {
			t.Setenv("XDG_STATE_HOME", t.TempDir())
			path := filepath.Join(axdir.State("opened"), openedName("chat"))
			if before != nil {
				if err := os.WriteFile(path, before, 0600); err != nil {
					t.Fatal(err)
				}
			}
			finish, err := BeginOpened("chat", time.Now())
			if err != nil {
				t.Fatal(err)
			}
			failure := errors.New("launch fixture failed")
			if err := finish(failure); err != failure {
				t.Fatalf("launch error changed: %v", err)
			}
			got, err := os.ReadFile(path)
			if before == nil {
				if !os.IsNotExist(err) {
					t.Fatalf("failed first launch created a timestamp: %q, %v", got, err)
				}
			} else if err != nil || !bytes.Equal(got, before) {
				t.Fatalf("previous timestamp changed: %q, %v", got, err)
			}
			if err := SaveOpened("chat", time.Now()); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestOpenedWriterProcess(t *testing.T) {
	at := os.Getenv("AX_OPENED_WRITER_TIME")
	if at == "" {
		return
	}
	timestamp, err := time.Parse(time.RFC3339Nano, at)
	if err != nil {
		t.Fatal(err)
	}
	fmt.Println("READY")
	if err := SaveOpened("chat", timestamp); err != nil {
		t.Fatal(err)
	}
}

func TestOpenedRollbackSerializesConcurrentWriter(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	at := time.Now().UTC()
	finish, err := BeginOpened("chat", at)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if finish != nil {
			finish(nil)
		}
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	command := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestOpenedWriterProcess$")
	next := at.Add(time.Second)
	command.Env = append(os.Environ(), "AX_OPENED_WRITER_TIME="+next.Format(time.RFC3339Nano))
	output, err := command.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	var stderr bytes.Buffer
	command.Stderr = &stderr
	if err := command.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- command.Wait(); close(done) }()
	t.Cleanup(func() { command.Process.Kill(); <-done })
	if line, err := bufio.NewReader(output).ReadString('\n'); err != nil || line != "READY\n" {
		t.Fatalf("writer start: %q, %v", line, err)
	}
	select {
	case err := <-done:
		t.Fatalf("writer bypassed pending open: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	failure := errors.New("exec failed")
	err = finish(failure)
	finish = nil
	if err != failure {
		t.Fatalf("rollback: %v", err)
	}
	if err := <-done; err != nil {
		t.Fatalf("writer failed: %v: %s", err, &stderr)
	}
	if got := OpenedAt("chat"); !got.Equal(next) {
		t.Fatalf("rollback overwrote later open: %v, want %v", got, next)
	}
}

func TestOpenedErrorsReleaseLockAndPreserveFailure(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	path := filepath.Join(axdir.State("opened"), openedName("chat"))
	if err := os.Mkdir(path, 0700); err != nil {
		t.Fatal(err)
	}
	if finish, err := BeginOpened("chat", time.Now()); err == nil {
		finish(nil)
		t.Fatal("unreadable previous timestamp accepted")
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := SaveOpened("chat", time.Now().Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	finish, err := BeginOpened("chat", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(filepath.Dir(path)); err != nil {
		finish(nil)
		t.Fatal(err)
	}
	failure := errors.New("exec failed")
	err = finish(failure)
	if !errors.Is(err, failure) || !strings.Contains(err.Error(), "restore last opened") {
		t.Fatalf("rollback hid a failure: %v", err)
	}
	if err := SaveOpened("chat", time.Now()); err != nil {
		t.Fatal(err)
	}
}
