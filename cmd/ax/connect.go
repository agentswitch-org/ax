package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/agentswitch-org/ax/internal/app"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/relayagent"
	"github.com/agentswitch-org/ax/internal/service"
)

func runConnectCommand(args []string, stdout, stderr io.Writer) int {
	var (
		serverURL, name, token, tokenFile, caFile string
		tokenEnv                                  = "AX_PEER_TOKEN"
		pollEvery                                 = 1500 * time.Millisecond
		insecureHTTP                              bool
	)
	if code, done := parseCLI(cliSpec{
		name: "ax connect",
		values: []valueFlag{
			fnFlag("--name", func(v string) { name = strings.TrimSpace(v) }),
			fnFlag("--token", func(v string) { token = strings.TrimSpace(v) }),
			fnFlag("--token-file", func(v string) { tokenFile = config.ExpandHome(strings.TrimSpace(v)) }),
			fnFlag("--token-env", func(v string) { tokenEnv = strings.TrimSpace(v) }),
			fnFlag("--ca-file", func(v string) { caFile = config.ExpandHome(strings.TrimSpace(v)) }),
			durationFlag("--poll", "--poll duration", &pollEvery),
		},
		bools:      map[string]func(){"--insecure-http": setBool(&insecureHTTP)},
		help:       connectUsage,
		helpWord:   true,
		usageOnErr: true,
		singlePos:  &serverURL,
	}, args, stdout, stderr); done {
		return code
	}
	if serverURL == "" {
		fmt.Fprintln(stderr, "ax connect: server URL is required")
		connectUsage(stderr)
		return 2
	}

	if token == "" && tokenFile != "" {
		raw, err := os.ReadFile(tokenFile)
		if err != nil {
			fmt.Fprintf(stderr, "ax connect: read --token-file: %v\n", err)
			return 1
		}
		token = strings.TrimSpace(string(raw))
	}
	if token == "" && tokenEnv != "" {
		token = strings.TrimSpace(os.Getenv(tokenEnv))
	}
	if token == "" {
		fmt.Fprintf(stderr, "ax connect: peer token required (pass --token-file, --token, or set %s)\n", tokenEnv)
		return 2
	}

	svc := service.New(service.Options{
		LoadConfig: func() (config.Config, error) {
			cfg, err := config.Load()
			if err != nil {
				return cfg, err
			}
			cfg.Hosts = nil
			return cfg, nil
		},
		LocalOnly:      true,
		PollInterval:   pollEvery,
		SetPermissions: app.SetSessionPermissions,
	})

	agent, err := relayagent.New(relayagent.Options{
		ServerURL:    serverURL,
		Name:         name,
		Token:        token,
		TokenEnv:     tokenEnv,
		CAFile:       caFile,
		InsecureHTTP: insecureHTTP,
		PollInterval: pollEvery,
		Service:      svc,
		Log:          stderr,
	})
	if err != nil {
		fmt.Fprintf(stderr, "ax connect: %v\n", err)
		return 2
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := agent.Run(ctx); err != nil {
		fmt.Fprintf(stderr, "ax connect: %v\n", err)
		return 1
	}
	return 0
}

func connectUsage(w io.Writer) {
	fmt.Fprint(w, `Usage: ax connect <server-url> [flags]

Open a persistent outbound WebSocket connection to an ax serve relay so this
machine's local sessions can be viewed and steered remotely without opening any
inbound SSH port.

Flags:
  --name NAME          Host alias to advertise (default: local hostname)
  --token-file PATH    Read peer bearer token from file (recommended, mode 0600)
  --token-env VAR      Environment variable containing peer bearer token (default: AX_PEER_TOKEN)
  --token SECRET       Explicit peer bearer token
  --ca-file PATH       Additional PEM CA certificate file to trust for wss://
  --poll DURATION      Local session poll interval (default: 1.5s)
  --insecure-http      Allow unencrypted ws:// to non-loopback servers
`)
}
