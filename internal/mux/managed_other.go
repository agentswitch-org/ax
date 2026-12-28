//go:build !darwin && !linux

package mux

import "net"

func viewerProcess(int) viewerProc                          { return viewerProc{uid: -1} }
func isDarwinLoginRoot(int, int) bool                       { return false }
func peerSocketCred(*net.UnixConn) (int, int, bool)         { return 0, 0, false }
func terminalIdentity(int, string, string) (string, string) { return "", "" }
