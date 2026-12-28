package testcmd

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/live"
)

const ownerSocket = "AX_TEST_SUPERVISOR_OWNER"

// OwnSupervisors pins detached test supervisors to t, not to an intermediate
// launcher or viewer. Only test binaries interpret the socket address. The
// return value is for fixtures that supply a complete replacement environment.
func OwnSupervisors(t testing.TB) string {
	t.Helper()
	// Test names in t.TempDir can exceed the Unix socket path limit.
	dir, err := os.MkdirTemp("", "ax-owner-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	path := filepath.Join(dir, "owner")
	ln, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	type pin struct {
		conn    *net.UnixConn
		pid     int
		started time.Time
	}
	var pins []pin
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			c, err := ln.AcceptUnix()
			if err != nil {
				if !errors.Is(err, net.ErrClosed) {
					t.Errorf("accept supervisor: %v", err)
				}
				return
			}
			// Record the supervisor while the registering process is still
			// waiting for acknowledgement, not by discovery during teardown.
			_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
			var pid uint32
			if err := binary.Read(c, binary.BigEndian, &pid); err != nil {
				c.Close()
				t.Errorf("register supervisor: %v", err)
				continue
			}
			started := live.ProcessStartedAt(int(pid))
			if pid <= 1 || started.IsZero() {
				c.Close()
				t.Errorf("cannot pin supervisor %d", pid)
				continue
			}
			pins = append(pins, pin{c, int(pid), started})
			_, _ = c.Write([]byte{1})
		}
	}()
	t.Cleanup(func() {
		ln.Close()
		<-done
		// Release all owners together, then wait for each private process
		// group to be reaped before removing the fixture's state.
		for _, p := range pins {
			_ = p.conn.CloseWrite()
		}
		deadline := time.Now().Add(5 * time.Second)
		for _, p := range pins {
			_ = p.conn.SetReadDeadline(deadline)
			var b [1]byte
			if _, err := p.conn.Read(b[:]); err != io.EOF {
				t.Errorf("waiting for fixture shutdown (supervisor %d): %v", p.pid, err)
			}
			p.conn.Close()
			// A full-binary fixture closes its pin from inside the harness.
			// Its supervisor still has to reap the group and release the claim.
			for live.ProcessStartedAt(p.pid).Equal(p.started) {
				if time.Now().After(deadline) {
					t.Errorf("supervisor %d did not exit before fixture cleanup", p.pid)
					break
				}
				time.Sleep(10 * time.Millisecond)
			}
		}
	})
	t.Setenv(ownerSocket, path)
	return ownerSocket + "=" + path
}

// RunOwned runs a test supervisor only while its test is alive.
// Kernel EOF also covers os.Exit, a panic or a killed test.
func RunOwned(serve func(context.Context) error) error {
	return runOwned(os.Getpid(), serve)
}

// RunHarness runs as the direct PTY child of an unmodified ax supervisor.
func RunHarness(run func(context.Context) error) error {
	return runOwned(os.Getppid(), run)
}

func runOwned(supervisor int, serve func(context.Context) error) error {
	path := os.Getenv(ownerSocket)
	if path == "" {
		return errors.New("missing test supervisor owner")
	}
	// An owned harness can itself launch another test supervisor. Pass on
	// the address, never a live copy of the test's end of the connection.
	c, err := net.DialTimeout("unix", path, 5*time.Second)
	if err != nil {
		return err
	}
	defer c.Close()
	if err := binary.Write(c, binary.BigEndian, uint32(supervisor)); err != nil {
		return err
	}
	var b [1]byte
	if _, err := io.ReadFull(c, b[:]); err != nil {
		return fmt.Errorf("register supervisor: %w", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		_, _ = c.Read(b[:])
		cancel()
	}()
	return serve(ctx)
}
