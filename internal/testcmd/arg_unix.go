//go:build unix

// Package testcmd builds native command line fixtures for transport tests.
package testcmd

import "github.com/agentswitch-org/ax/internal/shell"

// Arg encodes one literal argument for the configured transport parser.
func Arg(s string) string { return shell.QuotePosix(s) }
