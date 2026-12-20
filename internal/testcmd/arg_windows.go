// Package testcmd builds native command line fixtures for transport tests.
package testcmd

import "golang.org/x/sys/windows"

// Arg encodes one literal argument for the configured transport parser.
func Arg(s string) string { return windows.EscapeArg(s) }
