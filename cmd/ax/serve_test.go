//go:build !windows

package main

import (
	"net"
	"os"
	"path/filepath"
	"testing"
)

func TestPrepareUnixSocketPathSafety(t *testing.T) {
	dir, err := os.MkdirTemp("/tmp", "axsock-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })

	// Regular files must never be unlinked.
	reg := filepath.Join(dir, "keep.txt")
	if err := os.WriteFile(reg, []byte("precious"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := prepareUnixSocketPath(reg); err == nil {
		t.Fatalf("prepareUnixSocketPath allowed overwriting regular file")
	}
	if _, err := os.Stat(reg); err != nil {
		t.Fatalf("regular file was deleted: %v", err)
	}

	// Live listening unix socket must not be replaced.
	liveSock := filepath.Join(dir, "live.sock")
	ln, err := net.Listen("unix", liveSock)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	if err := prepareUnixSocketPath(liveSock); err == nil {
		t.Fatalf("prepareUnixSocketPath allowed overwriting active unix socket")
	}

	// Stale socket file is cleaned up cleanly.
	staleSock := filepath.Join(dir, "stale.sock")
	ln2, err := net.Listen("unix", staleSock)
	if err != nil {
		t.Fatal(err)
	}
	// Detach fd without removing path by renaming or closing via symlinked socket;
	// on macOS closing net.UnixListener removes the file unless SetUnlinkOnClose(false).
	ln2.(*net.UnixListener).SetUnlinkOnClose(false)
	_ = ln2.Close()
	if err := prepareUnixSocketPath(staleSock); err != nil {
		t.Fatalf("prepareUnixSocketPath failed on stale socket: %v", err)
	}
	if _, err := os.Stat(staleSock); !os.IsNotExist(err) {
		t.Fatalf("stale socket was not removed")
	}
}
