//go:build darwin || linux

package app

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/broker"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/service"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/creack/pty"
)

func TestAttachAndServiceResume(t *testing.T) {
	const id = "f6500243-5343-41b7-95eb-01a93c877012"
	if mode := os.Getenv("AX_TEST_ATTACH_GATE"); mode != "" {
		if mode == "direct" {
			// Reach the actual CLI handoff before allowing the direct exec to
			// publish its PID. A competing service must not place a window.
			execSessionFn = func(h config.Harness, row session.Session, override *string) error {
				fmt.Println("admitted")
				if _, err := io.ReadFull(os.Stdin, make([]byte, 1)); err != nil {
					return err
				}
				return execSession(h, row, override)
			}
		}
		args := []string{id[:8]}
		if mode == "direct" {
			// Only an explicit one-shot may use the direct pipe handoff.
			args = append(args, "--args", "--print")
		}
		App{mux: inactiveMux{}}.Attach(args)
		return
	}
	for _, mode := range []string{"direct", "viewer"} {
		t.Run(mode, func(t *testing.T) {
			home := isolate(t)
			t.Setenv("XDG_RUNTIME_DIR", home)
			t.Setenv("AX_TEST_ATTACH_GATE", mode)
			t.Setenv("PATH", home+":/bin:/usr/bin")
			t.Setenv("GORACE", "atexit_sleep_ms=0")
			writeClaudeTranscript(t, home, id, "saved")
			if err := os.WriteFile(filepath.Join(home, "claude"), []byte("#!/bin/sh\necho running:$AX_SESSION_ID\nread -r line\n"), 0700); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 6*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestAttachAndServiceResume$")
			cmd.Dir = home
			var output io.Reader
			var input io.WriteCloser
			if mode == "direct" {
				var err error
				input, err = cmd.StdinPipe()
				if err != nil {
					t.Fatal(err)
				}
				output, err = cmd.StdoutPipe()
				if err != nil {
					t.Fatal(err)
				}
				cmd.Stderr = os.Stderr
				if err := cmd.Start(); err != nil {
					t.Fatal(err)
				}
			} else {
				tty, err := pty.Start(cmd)
				if err != nil {
					t.Fatal(err)
				}
				input, output = tty, tty
			}
			defer func() {
				input.Close()
				cmd.Process.Kill()
				cmd.Wait()
				if info, ok := broker.Lookup(id); ok {
					_ = broker.Stop(context.Background(), id, info.RunID)
				}
			}()
			r := bufio.NewReader(output)
			await := func(text string) {
				t.Helper()
				if line, err := r.ReadString('\n'); err != nil || !strings.Contains(line, text) {
					t.Fatalf("waiting for %s: %q, %v", text, line, err)
				}
			}
			if mode == "direct" {
				await("admitted")
			} else {
				// A viewer can replay the first line as a positioned screen
				// repaint with no newline, even if the harness used echo.
				var frame strings.Builder
				var buf [4096]byte
				for !strings.Contains(frame.String(), "running:"+id) {
					n, err := r.Read(buf[:])
					frame.Write(buf[:n])
					if err != nil {
						t.Fatalf("waiting for running:%s: %q, %v", id, frame.String(), err)
					}
				}
				if info, ok := broker.Lookup(id); !ok || len(info.Clients) != 1 || info.Clients[0] != cmd.Process.Pid {
					t.Fatalf("missing interactive viewer: %+v", info)
				}
			}
			m := &recordingWindowMux{}
			var backend mux.Multiplexer = m
			if mode == "viewer" {
				// A headless service reuses the owner, without placing a second viewer.
				backend = inactiveMux{}
			}
			indexed := make(chan struct{}, 1)
			svc := service.New(service.Options{Mux: backend, AllowHeadless: true, IndexSessions: func(config.Config) []session.Session {
				indexed <- struct{}{}
				return []session.Session{{Details: session.Details{ID: id, Harness: "claude", Dir: home}}}
			}})
			result := make(chan error, 1)
			go func() { result <- svc.Resume(ctx, service.ResumeOptions{ID: id, NoFocus: true}) }()
			if mode == "direct" {
				select {
				case <-indexed:
				case err := <-result:
					t.Fatalf("service exited before lookup: %v", err)
				case <-ctx.Done():
					t.Fatal(ctx.Err())
				}
				select {
				case err := <-result:
					t.Fatalf("service passed pending CLI handoff: %v", err)
				case <-time.After(100 * time.Millisecond):
				}
				if _, err := io.WriteString(input, "x"); err != nil {
					t.Fatal(err)
				}
				await("running:" + id)
			}
			select {
			case err := <-result:
				if mode == "viewer" && err != nil || mode == "direct" && (err == nil || !strings.Contains(err.Error(), "already running")) || len(m.opens) != 0 {
					t.Fatalf("service resume: %v, placements: %v", err, m.opens)
				}
			case <-ctx.Done():
				t.Fatal("resume lock survived exec")
			}
		})
	}
}
