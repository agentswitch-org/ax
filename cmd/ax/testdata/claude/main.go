// Synthetic native harness for TestSupervisorUpgradeRealTwoBinaries.
package main

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/agentswitch-org/ax/internal/testcmd"
)

func main() {
	if err := testcmd.RunHarness(run); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(ctx context.Context) error {
	ctx, stop := signal.NotifyContext(ctx, syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	f, err := os.OpenFile(os.Getenv("AX_FAKE_HARNESS_LOG"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(f, "PID=%d ARGV=[%s]\n", os.Getpid(), strings.Join(os.Args[1:], "]["))
	f.Close()
	if err != nil {
		return err
	}
	regPath := filepath.Join(os.Getenv("AX_FAKE_CLAUDE_SESSIONS"), fmt.Sprintf("%d.json", os.Getpid()))
	payload := fmt.Sprintf(`{"pid":%d,"sessionId":%q,"startedAt":%d}`, os.Getpid(), os.Getenv("AX_FAKE_SESSION_ID"), time.Now().UnixMilli()+50)
	if err := os.WriteFile(regPath, []byte(payload), 0o600); err != nil {
		return err
	}
	defer os.Remove(regPath)
	stty := exec.CommandContext(ctx, "/bin/stty", "raw", "-echo")
	stty.Stdin = os.Stdin
	if err := stty.Run(); err != nil {
		return err
	}
	_, _ = os.Stdout.WriteString("\x1b[?2004hREADY\n")
	<-ctx.Done()
	return nil
}
