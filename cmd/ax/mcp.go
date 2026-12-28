package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/mcp"
	"github.com/agentswitch-org/ax/internal/policy"
	"github.com/agentswitch-org/ax/internal/service"
)

func mcpUsage(w io.Writer) {
	fmt.Fprint(w, `ax mcp: run the Model Context Protocol (MCP) stdio server

  ax mcp [--read-only] [--scopes SCOPES]

Options:
  --read-only        Disable all mutating MCP tools and AXQL write statements
  --scopes SCOPES    Comma-separated or repeatable capability scopes (overrides [mcp] config)
                     Valid: read, transcript:read, metadata:write, session:interact, session:lifecycle,
                            location:write, batch:write, remote:write, * / all

Exposes AgentSwitch Sessions, AXQL queries, transcript search, turns, Locations,
metrics, adapters, and scope-authorized metadata, interaction, lifecycle, and
Location tools over JSON-RPC 2.0 stdio.

Use ax_query_schema with {} to inspect available AXQL entities, bounds, and
authorized write capabilities. Authorized AXQL writes follow a 2-step preview
then explicit confirm token flow.
`)
}

func resolveMCPCapabilities(cfg config.Config, cliReadOnly bool, cliScopes []string, cliScopesSet bool) (service.Capabilities, error) {
	if cliScopesSet {
		parsed, err := policy.ParseScopes(cliScopes)
		if err != nil {
			return service.Capabilities{}, fmt.Errorf("invalid --scopes: %w", err)
		}
		if cliReadOnly {
			return service.ReadOnlyCapabilities(), nil
		}
		return policy.FromScopes(parsed, false)
	}
	if cliReadOnly {
		return service.ReadOnlyCapabilities(), nil
	}
	caps, err := cfg.MCP.EffectiveCapabilities()
	if err != nil {
		return service.Capabilities{}, fmt.Errorf("invalid [mcp] config: %w", err)
	}
	return caps, nil
}

func runMCPCommand(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	var (
		cliReadOnly  bool
		cliScopes    []string
		cliScopesSet bool
	)
	if code, done := parseCLI(cliSpec{
		name: "ax mcp",
		values: []valueFlag{
			fnFlag("--scopes", func(v string) {
				cliScopesSet = true
				for part := range strings.SplitSeq(v, ",") {
					cliScopes = append(cliScopes, part)
				}
			}),
		},
		bools: map[string]func(){
			"--read-only": setBool(&cliReadOnly),
		},
		requiredValues: true,
		help:           mcpUsage,
		helpWord:       true,
		unknownWord:    "flag",
	}, args, stdout, stderr); done {
		return code
	}

	if cliScopesSet {
		if _, err := policy.ParseScopes(cliScopes); err != nil {
			fmt.Fprintf(stderr, "ax mcp: invalid --scopes: %v\n", err)
			return 2
		}
	}

	cfg, err := config.Load()
	if err != nil {
		fmt.Fprintf(stderr, "ax mcp: load config: %v\n", err)
		return 1
	}

	caps, err := resolveMCPCapabilities(cfg, cliReadOnly, cliScopes, cliScopesSet)
	if err != nil {
		fmt.Fprintf(stderr, "ax mcp: %v\n", err)
		return 2
	}

	svc := service.New(service.Options{})
	srv, err := mcp.New(mcp.Options{Service: svc, Capabilities: &caps})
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
