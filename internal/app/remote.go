package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/agentswitch-org/ax/internal/axlog"
	"github.com/agentswitch-org/ax/internal/config"
	hostreg "github.com/agentswitch-org/ax/internal/hosts"
)

var shellWarned sync.Map

var (
	shellWarnMu  sync.Mutex
	shellWarnOut io.Writer
)

type shellWarnLog struct{}

func (shellWarnLog) Write(p []byte) (int, error) {
	axlog.Printf("%s", strings.TrimRight(string(p), "\n"))
	return len(p), nil
}

func logShellWarnings() (restore func()) {
	shellWarnMu.Lock()
	prev := shellWarnOut
	shellWarnOut = shellWarnLog{}
	shellWarnMu.Unlock()
	return func() {
		shellWarnMu.Lock()
		shellWarnOut = prev
		shellWarnMu.Unlock()
	}
}

func warnMissingShell(h config.Host) {
	if h.Shell != "" || h.RawArgv {
		return
	}

	if _, seen := shellWarned.LoadOrStore(h.Name, struct{}{}); seen {
		return
	}
	shellWarnMu.Lock()
	defer shellWarnMu.Unlock()
	out := io.Writer(os.Stderr)
	if shellWarnOut != nil {
		out = shellWarnOut
	}
	fmt.Fprintf(out, "ax: host %q: no shell set, defaulting to POSIX quoting. "+
		"If this host runs PowerShell/Windows, set shell = \"pwsh\" in its [[host]] block to avoid mis-quoting.\n", h.Name)
}

const remoteVerbTimeout = 20 * time.Second

func remoteOutput(h config.Host, timeout time.Duration, args ...string) ([]byte, error) {
	argv, err := transportArgv(h, transportRead, args...)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.WaitDelay = 100 * time.Millisecond
	out, err := cmd.Output()
	if ctx.Err() != nil {
		return out, fmt.Errorf("transport to %s: %w", h.Name, ctx.Err())
	}
	var ee *exec.ExitError
	if errors.As(err, &ee) && len(ee.Stderr) > 0 {
		err = fmt.Errorf("%w: %s", err, strings.TrimSpace(string(ee.Stderr)))
	}
	return out, err
}

func dehost(args []string) (host string, rest []string) {
	host, rest, _, _ = routeHostErr(args, nil, false)
	return host, rest
}

func dehostErr(args []string, multiID bool) (host string, rest []string, err error) {
	host, rest, _, err = routeHostErr(args, nil, multiID)
	return host, rest, err
}

func routeHost(args []string, takesValue func(string) bool) (host string, rest []string, streaming bool) {
	host, rest, streaming, _ = routeHostErr(args, takesValue, false)
	return host, rest, streaming
}

func routeHostErr(args []string, takesValue func(string) bool, multiID bool) (host string, rest []string, streaming bool, err error) {
	rest = make([]string, 0, len(args))
	firstBare := true
	afterDashDash := false
	for i := 0; i < len(args); i++ {
		a := args[i]
		if afterDashDash {
			rest = append(rest, a)
			continue
		}
		if a == "--" {
			afterDashDash = true
			rest = append(rest, a)
			continue
		}
		if a == "--follow" {
			streaming = true
		}
		if a == "--host" {
			if i+1 >= len(args) || args[i+1] == "" {
				return "", nil, false, fmt.Errorf("--host needs a value")
			}
			next := args[i+1]
			if host != "" && host != next {
				return "", nil, false, fmt.Errorf("conflicting hosts %q and %q", host, next)
			}
			host = next
			i++
			continue
		}
		if v, ok := strings.CutPrefix(a, "--host="); ok {
			if v == "" {
				return "", nil, false, fmt.Errorf("--host needs a value")
			}
			if host != "" && host != v {
				return "", nil, false, fmt.Errorf("conflicting hosts %q and %q", host, v)
			}
			host = v
			continue
		}
		if takesValue != nil && takesValue(a) {
			rest = append(rest, a)
			if i+1 < len(args) {
				i++
				rest = append(rest, args[i])
			}
			continue
		}
		if (firstBare || multiID) && !strings.HasPrefix(a, "-") {
			firstBare = false
			if h, id, ok := strings.Cut(a, "/"); ok && h != "" {
				if host != "" && host != h {
					return "", nil, false, fmt.Errorf("conflicting hosts %q and %q", host, h)
				}
				host = h
				rest = append(rest, id)
				continue
			}
		}
		rest = append(rest, a)
	}
	return host, rest, streaming, nil
}

func findHost(name string) (config.Host, bool) {
	cfg := loadConfig()
	for _, h := range hostreg.Merge(cfg.Hosts) {
		if h.Name == name {
			return h, true
		}
	}
	return config.Host{}, false
}

func lookupHost(name string) config.Host {
	if h, ok := findHost(name); ok {
		return h
	}
	exitf(1, "ax: unknown host %q", name)
	return config.Host{}
}

type transportMode int

const (
	transportRead transportMode = iota
	transportStream
	transportInteractive
)

func transportArgv(h config.Host, mode transportMode, axArgs ...string) ([]string, error) {
	fields, ssh, err := h.TransportFields(mode == transportInteractive)
	if err != nil {
		return nil, err
	}
	if ssh {
		if mode != transportInteractive {
			fields = slices.DeleteFunc(fields, func(field string) bool { return field == "-t" || field == "-tt" })
			if mode == transportRead {
				fields = injectSSHOpts(fields)
			}
		}
		warnMissingShell(h)
	}
	return append(fields, h.AXWords(axArgs...)...), nil
}

func injectSSHOpts(fields []string) []string {
	lower := strings.ToLower(strings.Join(fields, " "))
	var opts []string
	if !strings.Contains(lower, "batchmode=") {
		opts = append(opts, "-o", "BatchMode=yes")
	}
	if !strings.Contains(lower, "connecttimeout=") {
		opts = append(opts, "-o", "ConnectTimeout=8")
	}
	if len(opts) == 0 {
		return fields
	}
	return slices.Concat(fields[:1], opts, fields[1:])
}

func remoteArgv(h config.Host, verb string, args []string, streaming bool) ([]string, error) {
	mode := transportRead
	if streaming {
		mode = transportStream
	}
	return transportArgv(h, mode, append([]string{verb}, args...)...)
}

func (a App) remoteVerb(verb, host string, args []string, streaming bool) {
	code := remoteVerbExitCode(context.Background(), verb, host, args, streaming)
	if code != 0 {
		os.Exit(code)
	}
}

type remoteCommandFunc func(ctx context.Context, prog string, argv []string) error

var runRemoteCommand remoteCommandFunc = func(ctx context.Context, prog string, argv []string) error {
	c := exec.CommandContext(ctx, prog, argv...)
	c.Stdin, c.Stdout, c.Stderr = os.Stdin, os.Stdout, os.Stderr
	return c.Run()
}

func remoteVerbExitCode(parent context.Context, verb, host string, args []string, streaming bool) int {
	if parent == nil {
		parent = context.Background()
	}
	h, ok := findHost(host)
	if !ok {
		fmt.Fprintf(os.Stderr, "ax: unknown host %q\n", host)
		return 1
	}
	argv, err := remoteArgv(h, verb, args, streaming)
	if err != nil {
		return remoteCommandExitCode(parent, host, err)
	}

	ctx := parent
	cancel := context.CancelFunc(func() {})
	if !streaming {
		ctx, cancel = context.WithTimeout(ctx, remoteVerbTimeout)
	}
	defer cancel()

	err = runRemoteCommand(ctx, argv[0], argv[1:])
	return remoteCommandExitCode(ctx, host, err)
}

func remoteCommandExitCode(ctx context.Context, host string, err error) int {
	if err == nil {
		return 0
	}
	if ctx.Err() == context.DeadlineExceeded {
		fmt.Fprintf(os.Stderr, "ax: transport to %s timed out\n", host)
		return 255
	}
	if ctx.Err() == context.Canceled {
		return 124
	}
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		switch code := ee.ExitCode(); {
		case code == 255:
			fmt.Fprintf(os.Stderr, "ax: transport to %s failed\n", host)
			return 255
		case code >= 0:
			return code
		}
	}

	fmt.Fprintf(os.Stderr, "ax: transport to %s failed: %v\n", host, err)
	return 255
}
