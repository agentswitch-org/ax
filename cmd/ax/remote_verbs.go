package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/agentswitch-org/ax/internal/app"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/service"
	"github.com/agentswitch-org/ax/internal/session"
)

func hasLeadingFlag(args []string, flag string) bool {
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			return false
		}
		if a == flag {
			return true
		}
		switch a {
		case "--dir", "--host", "--model", "--target", "--args", "--location-json":
			i++
			continue
		}
		if !strings.HasPrefix(a, "-") {
			return false
		}
	}
	return false
}

// hasAttachFlag scans past positional Session IDs before `--` so both
// `ax attach --detach ID` and `ax attach ID --detach` reach detached dispatch.
func hasAttachFlag(args []string, flag string) bool {
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			return false
		}
		if a == flag {
			return true
		}
		switch a {
		case "--host", "--args":
			i++
			continue
		}
	}
	return false
}

func newLaunchService(cfg config.Config, m mux.Multiplexer, allowBootstrap bool) *service.Service {
	var resolved mux.Multiplexer
	if allowBootstrap {
		resolved = mux.EnsureForLaunch(m, cfg)
	}
	opts := service.Options{
		SetPermissions: func(_ context.Context, c config.Config, mx mux.Multiplexer, s session.Session, mode string) error {
			return app.SetSessionPermissions(c, mx, s, mode)
		},
	}
	if resolved != nil {
		opts.Mux = resolved
	}
	return service.New(opts)
}

func resolveDetachedHostID(flagHost, id string) (string, bool, error) {
	flagHost = strings.TrimSpace(flagHost)
	if strings.EqualFold(flagHost, "local") {
		flagHost = ""
	}
	if idHost, remoteID, hasSlash := strings.Cut(id, "/"); hasSlash {
		if idHost == "" || remoteID == "" || strings.Contains(remoteID, "/") || strings.EqualFold(idHost, "local") {
			return "", false, fmt.Errorf("%w: invalid peer Session key %q", service.ErrInvalidInput, id)
		}
		if flagHost != "" && flagHost != idHost {
			return "", false, fmt.Errorf("%w: conflicting hosts %q and %q", service.ErrInvalidInput, flagHost, idHost)
		}
		return idHost + "/" + remoteID, true, nil
	}
	if flagHost != "" {
		return flagHost + "/" + id, true, nil
	}
	return id, false, nil
}

// runDetachedNew handles non-interactive detached Session launches:
//
//	ax new --detach --dir <path> [--host H] [--model M] [--yolo] [--target T] [--location-json JSON] [--json] <harness> [-- <args...>]
func runDetachedNew(cfg config.Config, m mux.Multiplexer, args []string, stdout, stderr io.Writer) int {
	var (
		host         string
		dir          string
		model        string
		target       string
		locationJSON string
		yolo         bool
		jsonOut      bool
		harness      string
		extra        []string
	)
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			if harness == "" {
				if i+1 < len(args) {
					harness = args[i+1]
					extra = append(extra, args[i+2:]...)
				}
			} else {
				extra = append(extra, args[i+1:]...)
			}
			break
		}
		if harness != "" {
			extra = append(extra, args[i:]...)
			break
		}
		switch {
		case arg == "--detach":
			continue
		case arg == "--yolo":
			yolo = true
		case arg == "--json":
			jsonOut = true
		case arg == "--host" && i+1 < len(args):
			host = args[i+1]
			i++
		case strings.HasPrefix(arg, "--host="):
			host = strings.TrimPrefix(arg, "--host=")
		case arg == "--dir" && i+1 < len(args):
			dir = args[i+1]
			i++
		case strings.HasPrefix(arg, "--dir="):
			dir = strings.TrimPrefix(arg, "--dir=")
		case arg == "--model" && i+1 < len(args):
			model = args[i+1]
			i++
		case strings.HasPrefix(arg, "--model="):
			model = strings.TrimPrefix(arg, "--model=")
		case arg == "--target" && i+1 < len(args):
			target = args[i+1]
			i++
		case strings.HasPrefix(arg, "--target="):
			target = strings.TrimPrefix(arg, "--target=")
		case arg == "--location-json" && i+1 < len(args):
			locationJSON = args[i+1]
			i++
		case strings.HasPrefix(arg, "--location-json="):
			locationJSON = strings.TrimPrefix(arg, "--location-json=")
		case strings.HasPrefix(arg, "-"):
			fmt.Fprintf(stderr, "ax new: unknown flag %q\n", arg)
			return 2
		default:
			harness = arg
		}
	}
	if strings.TrimSpace(harness) == "" || strings.TrimSpace(dir) == "" {
		fmt.Fprintln(stderr, "usage: ax new --detach --dir <path> [--host H] [--model M] [--yolo] [--target T] [--location-json JSON] [--json] <harness> [-- <args...>]")
		return 2
	}
	var loc *service.TargetLocation
	if strings.TrimSpace(locationJSON) != "" {
		var parsed service.TargetLocation
		if err := json.Unmarshal([]byte(locationJSON), &parsed); err != nil {
			fmt.Fprintf(stderr, "ax new: invalid --location-json: %v\n", err)
			return 2
		}
		loc = &parsed
	}

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	isRemote := host != "" && !strings.EqualFold(strings.TrimSpace(host), "local")
	svc := newLaunchService(cfg, m, !isRemote)
	res, err := svc.Launch(ctx, service.LaunchOptions{
		Host:     host,
		Harness:  harness,
		Dir:      dir,
		Model:    model,
		Yolo:     yolo,
		Target:   target,
		Location: loc,
		Args:     extra,
		Focus:    false,
	})
	if err != nil {
		fmt.Fprintf(stderr, "ax new: %v\n", err)
		return exitCodeForServiceErr(err)
	}
	if jsonOut {
		if err := json.NewEncoder(stdout).Encode(res); err != nil {
			fmt.Fprintf(stderr, "ax new: encode result: %v\n", err)
			return 1
		}
		return 0
	}
	fmt.Fprintln(stdout, res.ID)
	return 0
}

// runDetachedAttach handles non-interactive detached Session resume:
//
//	ax attach --detach [--host H] [--yolo] [--restore-target] [--args <flags>] <id>
func runDetachedAttach(cfg config.Config, m mux.Multiplexer, args []string, stdout, stderr io.Writer) int {
	var (
		host          string
		id            string
		extraArgs     string
		yolo          bool
		restoreTarget bool
	)
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			if i+1 < len(args) {
				if id == "" {
					id = args[i+1]
				} else {
					fmt.Fprintf(stderr, "ax attach: unexpected argument %q\n", args[i+1])
					return 2
				}
				if i+2 < len(args) {
					fmt.Fprintf(stderr, "ax attach: unexpected argument %q\n", args[i+2])
					return 2
				}
			}
			break
		}
		switch {
		case arg == "--detach":
			continue
		case arg == "--yolo":
			yolo = true
		case arg == "--restore-target":
			restoreTarget = true
		case arg == "--host" && i+1 < len(args):
			host = args[i+1]
			i++
		case strings.HasPrefix(arg, "--host="):
			host = strings.TrimPrefix(arg, "--host=")
		case arg == "--args" && i+1 < len(args):
			extraArgs = args[i+1]
			i++
		case strings.HasPrefix(arg, "--args="):
			extraArgs = strings.TrimPrefix(arg, "--args=")
		case strings.HasPrefix(arg, "-"):
			fmt.Fprintf(stderr, "ax attach: unknown flag %q\n", arg)
			return 2
		default:
			if id != "" {
				fmt.Fprintf(stderr, "ax attach: unexpected argument %q\n", arg)
				return 2
			}
			id = arg
		}
	}
	if strings.TrimSpace(id) == "" {
		fmt.Fprintln(stderr, "usage: ax attach --detach [--host H] [--yolo] [--restore-target] [--args <flags>] <id>")
		return 2
	}
	resolvedID, isRemote, err := resolveDetachedHostID(host, strings.TrimSpace(id))
	if err != nil {
		fmt.Fprintf(stderr, "ax attach: %v\n", err)
		return exitCodeForServiceErr(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	svc := newLaunchService(cfg, m, !isRemote)
	if err := svc.Resume(ctx, service.ResumeOptions{
		ID:            resolvedID,
		Yolo:          yolo,
		Args:          extraArgs,
		NoFocus:       true,
		RestoreTarget: restoreTarget,
	}); err != nil {
		fmt.Fprintf(stderr, "ax attach: %v\n", err)
		return exitCodeForServiceErr(err)
	}
	_ = stdout
	return 0
}

// runPermissionsCommand handles CLI YOLO permission toggling:
//
//	ax permissions [--host H] <id> on|off
func runPermissionsCommand(cfg config.Config, m mux.Multiplexer, args []string, stdout, stderr io.Writer) int {
	var (
		host string
		pos  []string
	)
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			pos = append(pos, args[i+1:]...)
			break
		}
		switch {
		case arg == "--host" && i+1 < len(args):
			host = args[i+1]
			i++
		case strings.HasPrefix(arg, "--host="):
			host = strings.TrimPrefix(arg, "--host=")
		case strings.HasPrefix(arg, "-"):
			fmt.Fprintf(stderr, "ax permissions: unknown flag %q\n", arg)
			return 2
		default:
			pos = append(pos, arg)
		}
	}
	if len(pos) != 2 {
		fmt.Fprintln(stderr, "usage: ax permissions [--host H] <id> on|off")
		return 2
	}
	id, mode := pos[0], strings.ToLower(strings.TrimSpace(pos[1]))
	if mode != "on" && mode != "off" {
		fmt.Fprintf(stderr, "ax permissions: mode must be \"on\" or \"off\" (got %q)\n", pos[1])
		return 2
	}
	resolvedID, isRemote, err := resolveDetachedHostID(host, strings.TrimSpace(id))
	if err != nil {
		fmt.Fprintf(stderr, "ax permissions: %v\n", err)
		return exitCodeForServiceErr(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	svc := newLaunchService(cfg, m, !isRemote)
	if err := svc.SetPermissions(ctx, resolvedID, mode); err != nil {
		fmt.Fprintf(stderr, "ax permissions: %v\n", err)
		return exitCodeForServiceErr(err)
	}
	_ = stdout
	return 0
}

func exitCodeForServiceErr(err error) int {
	if errors.Is(err, service.ErrInvalidInput) {
		return 2
	}
	return 1
}
