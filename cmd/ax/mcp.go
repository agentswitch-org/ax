package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"

	"github.com/agentswitch-org/ax/internal/mcp"
	"github.com/agentswitch-org/ax/internal/service"
)

func runMCPCommand(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	readOnly := false
	for _, arg := range args {
		switch arg {
		case "-h", "--help", "help":
			fmt.Fprint(stdout, `ax mcp: run the Model Context Protocol (MCP) stdio server

  ax mcp [--read-only]

Exposes AgentSwitch Sessions, transcript search, turns, Locations, metrics, adapters,
and (unless --read-only) focus/send/metadata tools over JSON-RPC 2.0 stdio.
`)
			return 0
		case "--read-only":
			readOnly = true
		default:
			fmt.Fprintf(stderr, "ax mcp: unknown flag %q\n", arg)
			return 2
		}
	}

	svc := service.New(service.Options{})
	srv, err := mcp.New(mcp.Options{Service: svc, ReadOnly: readOnly})
	if err != nil {
		fmt.Fprintf(stderr, "ax mcp: %v\n", err)
		return 1
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := srv.Serve(ctx, stdin, stdout); err != nil && ctx.Err() == nil {
		fmt.Fprintf(stderr, "ax mcp: %v\n", err)
		return 1
	}
	return 0
}
