package update

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/agentswitch-org/ax/internal/axdir"
	"github.com/agentswitch-org/ax/internal/axlog"
	"github.com/agentswitch-org/ax/internal/config"
)

// One short-lived process for an opted-in interactive picker. Never start a
// second picker, wait for the network on the input loop, or write to the TTY.
func Start(cfg config.Config) {
	if runtime.GOOS == "windows" || !due(cfg, time.Now()) {
		return
	}
	exe, err := os.Executable()
	if err == nil {
		cmd := exec.Command(exe, "__ax_auto_update")
		cmd.Args[0] = os.Args[0] // preserve a symlink invocation for the ownership check
		err = detach(cmd)
	}
	if err != nil {
		axlog.Printf("automatic update: %v", err)
	}
}

func due(cfg config.Config, now time.Time) bool {
	if offline(cfg) || (!cfg.AutoUpdate && len(cfg.AutoUpdateHosts) == 0) {
		return false
	}
	fi, err := os.Stat(axdir.StatePath("update-check"))
	return os.IsNotExist(err) || err == nil && now.Sub(fi.ModTime()) >= 24*time.Hour
}

func Automatic() {
	cfg, err := config.Load()
	if err != nil || !due(cfg, time.Now()) {
		return
	}
	lock, err := os.OpenFile(filepath.Join(axdir.State(), "update-check.lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		axlog.Printf("automatic update: cannot open lock: %v", err)
		return
	}
	defer lock.Close()
	if axdir.Lock(lock, false) != nil || !due(cfg, time.Now()) {
		return
	}
	if err := axdir.WriteFileAtomic(axdir.StatePath("update-check"), nil, 0600); err != nil {
		axlog.Printf("automatic update: cannot record attempt: %v", err)
		return
	}
	var targets []string
	if cfg.AutoUpdate && Current().supported() {
		targets = append(targets, "")
	}
	for _, host := range cfg.AutoUpdateHosts {
		if strings.TrimSpace(host) != "" && !slices.Contains(targets, host) {
			targets = append(targets, host)
		}
	}
	client := githubClient()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	for _, name := range targets {
		child, stop := context.WithTimeout(ctx, timeout)
		r, err := run(child, client, cfg, options{host: name, channel: "stable", automatic: true})
		stop()
		if err != nil {
			axlog.Printf("automatic update %q: %v", r.Host, err)
		} else {
			axlog.Printf("automatic update %q: %s", r.Host, r.Message)
		}
		if ctx.Err() != nil {
			return
		}
	}
}
