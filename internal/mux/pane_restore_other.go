//go:build !darwin && !freebsd && !openbsd && !netbsd && !linux

package mux

func ttyAtShellLineEditor(string, string) bool {
	return false
}
