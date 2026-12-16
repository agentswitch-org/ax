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
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/relayagent"
	"github.com/agentswitch-org/ax/internal/service"
	"github.com/agentswitch-org/ax/internal/session"
)

func runConnectCommand(args []string, stdout, stderr io.Writer) int {
	var (
		serverURL    string
		name         string
		token        string
		tokenFile    string
		tokenEnv     = "AX_PEER_TOKEN"
		caFile       string
		pollEvery    = 1500 * time.Millisecond
		insecureHTTP bool
	)

	for i := 0; i < len(args); i++ {
		arg := args[i]
		switch {
		case arg == "-h" || arg == "--help" || arg == "help":
			connectUsage(stdout)
			return 0
		case arg == "--insecure-http":
			insecureHTTP = true
		case arg == "--name" && i+1 < len(args):
			name = strings.TrimSpace(args[i+1])
			i++
		case strings.HasPrefix(arg, "--name="):
			name = strings.TrimSpace(strings.TrimPrefix(arg, "--name="))
		case arg == "--token" && i+1 < len(args):
			token = strings.TrimSpace(args[i+1])
			i++
		case strings.HasPrefix(arg, "--token="):
			token = strings.TrimSpace(strings.TrimPrefix(arg, "--token="))
		case arg == "--token-file" && i+1 < len(args):
			tokenFile = config.ExpandHome(strings.TrimSpace(args[i+1]))
			i++
		case strings.HasPrefix(arg, "--token-file="):
			tokenFile = config.ExpandHome(strings.TrimSpace(strings.TrimPrefix(arg, "--token-file=")))
		case arg == "--token-env" && i+1 < len(args):
			tokenEnv = strings.TrimSpace(args[i+1])
			i++
		case strings.HasPrefix(arg, "--token-env="):
			tokenEnv = strings.TrimSpace(strings.TrimPrefix(arg, "--token-env="))
		case arg == "--ca-file" && i+1 < len(args):
			caFile = config.ExpandHome(strings.TrimSpace(args[i+1]))
			i++
		case strings.HasPrefix(arg, "--ca-file="):
			caFile = config.ExpandHome(strings.TrimSpace(strings.TrimPrefix(arg, "--ca-file=")))
		case arg == "--poll" && i+1 < len(args):
			d, err := time.ParseDuration(args[i+1])
			if err != nil || d <= 0 {
				fmt.Fprintf(stderr, "ax connect: invalid --poll duration %q\n", args[i+1])
				return 2
			}
			pollEvery = d
			i++
		case strings.HasPrefix(arg, "--poll="):
			raw := strings.TrimPrefix(arg, "--poll=")
			d, err := time.ParseDuration(raw)
			if err != nil || d <= 0 {
				fmt.Fprintf(stderr, "ax connect: invalid --poll duration %q\n", raw)
				return 2
			}
			pollEvery = d
		case strings.HasPrefix(arg, "-"):
			fmt.Fprintf(stderr, "ax connect: unknown flag %q\n", arg)
			connectUsage(stderr)
			return 2
		default:
			if serverURL != "" {
				fmt.Fprintf(stderr, "ax connect: unexpected argument %q\n", arg)
				connectUsage(stderr)
				return 2
			}
			serverURL = arg
		}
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
		LocalOnly:    true,
		PollInterval: pollEvery,
		SetPermissions: func(_ context.Context, cfg config.Config, m mux.Multiplexer, s session.Session, mode string) error {
			return app.SetSessionPermissions(cfg, m, s, mode)
		},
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
