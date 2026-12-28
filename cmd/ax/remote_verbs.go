package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	"github.com/agentswitch-org/ax/internal/app"
	"github.com/agentswitch-org/ax/internal/caller"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/service"
)

func hasArgFlag(args []string, flag string, stopAtPos bool, valueFlags ...string) bool {
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			return false
		}
		if a == flag || (stopAtPos && flag == "--parent" && strings.HasPrefix(a, "--parent=")) {
			return true
		}
		if slices.Contains(valueFlags, a) {
			i++
			continue
		}
		if stopAtPos && !strings.HasPrefix(a, "-") {
			return false
		}
	}
	return false
}

func hasLeadingFlag(args []string, flag string) bool {
	return hasArgFlag(args, flag, true, "--dir", "--host", "--model", "--target", "--args", "--location-json", "--parent")
}

// hasAttachFlag scans past positional Session IDs before `--` so both
// `ax attach --detach ID` and `ax attach ID --detach` reach detached dispatch.
func hasAttachFlag(args []string, flag string) bool {
	return hasArgFlag(args, flag, false, "--host", "--args", "--model", "--target", "--location-json")
}

func newLaunchService(cfg config.Config, m mux.Multiplexer, allowBootstrap bool) *service.Service {
	opts := service.Options{
		AllowHeadless:  true,
		SetPermissions: app.SetSessionPermissions,
	}
	if allowBootstrap {
		opts.Mux = mux.EnsureForLaunch(m, cfg)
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

func cliContext(timeout time.Duration) (context.Context, context.CancelFunc) {
	return context.WithTimeout(caller.CLI(context.Background()), timeout)
}

// runDetachedNew handles non-interactive detached Session launches:
//
//	ax new --detach --dir <path> [--parent ID] [--host H] [--model M] [--yolo] [--target T] [--location-json JSON] [--json] <harness> [-- <args...>]
func runDetachedNew(cfg config.Config, m mux.Multiplexer, args []string, stdout, stderr io.Writer) int {
	var (
		parent, host, dir, model, target, locationJSON, harness string
		yolo, jsonOut                                           bool
		extra                                                   []string
	)
	valueFlags := []valueFlag{
		strFlag("--host", &host),
		strFlag("--dir", &dir),
		strFlag("--model", &model),
		strFlag("--target", &target),
		strFlag("--location-json", &locationJSON),
	}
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
		if matchValueFlags(args, &i, valueFlags) {
			continue
		}
		switch {
		case arg == "--detach":
			continue
		case arg == "--yolo":
			yolo = true
		case arg == "--json":
			jsonOut = true
		case arg == "--parent" || strings.HasPrefix(arg, "--parent="):
			_, value, inline := strings.Cut(arg, "=")
			if !inline && i+1 < len(args) {
				i++
				value = args[i]
			}
			if parent != "" || !service.ValidDelegateParent(value) {
				fmt.Fprintln(stderr, "ax new: --parent requires one full Session ID (UUID or ses_ ID)")
				return 2
			}
			parent = value
		case strings.HasPrefix(arg, "-"):
			fmt.Fprintf(stderr, "ax new: unknown flag %q\n", arg)
			return 2
		default:
			harness = arg
		}
	}
	if strings.TrimSpace(harness) == "" || strings.TrimSpace(dir) == "" {
		fmt.Fprintln(stderr, "usage: ax new --detach --dir <path> [--parent ID] [--host H] [--model M] [--yolo] [--target T] [--location-json JSON] [--json] <harness> [-- <args...>]")
		return 2
	}
	if parent != "" && strings.EqualFold(strings.TrimSpace(harness), "shell") {
		fmt.Fprintln(stderr, "ax new: --parent requires an agent harness, not a shell")
		return 2
	}
	if !cfg.TagDelegatesOn() {
		parent = ""
	}
	loc, err := parseLocationJSON(locationJSON)
	if err != nil {
		fmt.Fprintf(stderr, "ax new: %v\n", err)
		return 2
	}

	ctx, cancel := cliContext(20 * time.Second)
	defer cancel()
	isRemote := host != "" && !strings.EqualFold(strings.TrimSpace(host), "local")
	res, err := newLaunchService(cfg, m, !isRemote).Launch(ctx, service.LaunchOptions{
		Host: host, Harness: harness, Dir: dir, Model: model, Yolo: yolo,
		Target: target, Location: loc, Args: extra, DelegateParent: parent,
	})
	if err != nil && res.ID == "" {
		fmt.Fprintf(stderr, "ax new: %v\n", err)
		return exitCodeForServiceErr(err)
	}
	var outputErr error
	if jsonOut {
		outputErr = json.NewEncoder(stdout).Encode(res)
	} else {
		_, outputErr = fmt.Fprintln(stdout, res.ID)
	}
	if outputErr != nil {
		err = errors.Join(err, fmt.Errorf("write result: %w", outputErr))
	}
	if err != nil {
		key := res.ID
		if res.Host != "" {
			key = res.Host + "/" + key
		}
		fmt.Fprintf(stderr, "ax new: launched %s; do not retry the launch: %v\n", key, err)
		return 1
	}
	return 0
}

// runDetachedAttach handles non-interactive detached Session resume:
//
//	ax attach --detach [--host H] [--yolo] [--restore-target] [--args <flags>] <id>
func runDetachedAttach(cfg config.Config, m mux.Multiplexer, args []string, stdout, stderr io.Writer) int {
	var (
		host, id, model, target, locationJSON, extraArgs string
		yolo, restoreTarget                              bool
	)
	valueFlags := []valueFlag{
		strFlag("--host", &host),
		strFlag("--model", &model),
		strFlag("--target", &target),
		strFlag("--location-json", &locationJSON),
		strFlag("--args", &extraArgs),
	}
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
		if matchValueFlags(args, &i, valueFlags) {
			continue
		}
		switch {
		case arg == "--detach":
			continue
		case arg == "--yolo":
			yolo = true
		case arg == "--restore-target":
			restoreTarget = true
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
		fmt.Fprintln(stderr, "usage: ax attach --detach [--host H] [--model M] [--yolo] [--restore-target] [--target T] [--location-json JSON] [--args <flags>] <id>")
		return 2
	}
	loc, err := parseLocationJSON(locationJSON)
	if err != nil {
		fmt.Fprintf(stderr, "ax attach: %v\n", err)
		return 2
	}
	resolvedID, isRemote, err := resolveDetachedHostID(host, strings.TrimSpace(id))
	if err != nil {
		fmt.Fprintf(stderr, "ax attach: %v\n", err)
		return exitCodeForServiceErr(err)
	}
	ctx, cancel := cliContext(20 * time.Second)
	defer cancel()
	if err := newLaunchService(cfg, m, !isRemote).Resume(ctx, service.ResumeOptions{
		ID: resolvedID, Model: model, Yolo: yolo, Args: extraArgs, Target: target,
		Location: loc, NoFocus: true, RestoreTarget: restoreTarget,
	}); err != nil {
		fmt.Fprintf(stderr, "ax attach: %s\n", app.AttachDiagnostic(err))
		return exitCodeForServiceErr(err)
	}
	_ = stdout
	return 0
}

func runForkCommand(cfg config.Config, m mux.Multiplexer, args []string, stdout, stderr io.Writer) int {
	var (
		srcHost, destHost, harnessName, dir, model, name, extraArgs, target, locationJSON, id string
		yolo, noLaunch, focus, jsonOut                                                        bool
	)
	valueFlags := []valueFlag{
		strFlag("--host", &srcHost),
		strFlag("--to-host", &destHost),
		strFlag("--to", &harnessName),
		strFlag("--dir", &dir),
		strFlag("--model", &model),
		strFlag("--name", &name),
		strFlag("--args", &extraArgs),
		strFlag("--target", &target),
		strFlag("--location-json", &locationJSON),
	}
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			if i+1 < len(args) && id == "" {
				id = args[i+1]
			}
			break
		}
		if matchValueFlags(args, &i, valueFlags) {
			continue
		}
		switch {
		case arg == "--yolo":
			yolo = true
		case arg == "--no-launch":
			noLaunch = true
		case arg == "--focus":
			focus = true
		case arg == "--json":
			jsonOut = true
		case strings.HasPrefix(arg, "-"):
			fmt.Fprintf(stderr, "ax fork: unknown flag %q\n", arg)
			return 2
		default:
			if id != "" {
				fmt.Fprintf(stderr, "ax fork: unexpected argument %q\n", arg)
				return 2
			}
			id = arg
		}
	}
	if strings.TrimSpace(id) == "" {
		fmt.Fprintln(stderr, "usage: ax fork [--host SRC] <id> [--to-host DST] [--to HARNESS] [--dir PATH] [--model MODEL] [--name NAME] [--yolo] [--no-launch] [--json]")
		return 2
	}
	resolvedID, _, err := resolveDetachedHostID(srcHost, strings.TrimSpace(id))
	if err != nil {
		fmt.Fprintf(stderr, "ax fork: %v\n", err)
		return exitCodeForServiceErr(err)
	}
	loc, err := parseLocationJSON(locationJSON)
	if err != nil {
		fmt.Fprintf(stderr, "ax fork: %v\n", err)
		return 2
	}
	launch := !noLaunch
	wantLocalMux := launch && (strings.EqualFold(strings.TrimSpace(destHost), "local") || (destHost == "" && !strings.Contains(resolvedID, "/")))
	ctx, cancel := cliContext(60 * time.Second)
	defer cancel()
	res, err := newLaunchService(cfg, m, wantLocalMux).Fork(ctx, service.ForkOptions{
		ID: resolvedID, DestHost: destHost, Harness: harnessName, Dir: dir, Model: model,
		Name: name, Yolo: yolo, Args: extraArgs, Target: target, Location: loc,
		Launch: &launch, Focus: focus,
	})
	if err != nil {
		fmt.Fprintf(stderr, "ax fork: %v\n", err)
		return exitCodeForServiceErr(err)
	}
	if jsonOut {
		if err := json.NewEncoder(stdout).Encode(res); err != nil {
			fmt.Fprintf(stderr, "ax fork: encode result: %v\n", err)
			return 1
		}
		if launch && res.LaunchError != "" {
			fmt.Fprintf(stderr, "ax fork: created %s, but launch failed: %s\n", res.Key, res.LaunchError)
			return 1
		}
		return 0
	}
	fmt.Fprintln(stdout, res.Key)
	if launch && res.LaunchError != "" {
		fmt.Fprintf(stderr, "ax fork: launch failed: %s\n", res.LaunchError)
		return 1
	}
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
		if v, ok := takeFlagValue(args, &i, "--host"); ok {
			host = v
			continue
		}
		if strings.HasPrefix(arg, "-") {
			fmt.Fprintf(stderr, "ax permissions: unknown flag %q\n", arg)
			return 2
		}
		pos = append(pos, arg)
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
	ctx, cancel := cliContext(20 * time.Second)
	defer cancel()
	if err := newLaunchService(cfg, m, !isRemote).SetPermissions(ctx, resolvedID, mode); err != nil {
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
