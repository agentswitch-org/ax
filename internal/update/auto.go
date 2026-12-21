package update

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/agentswitch-org/ax/internal/axdir"
	"github.com/agentswitch-org/ax/internal/axlog"
	"github.com/agentswitch-org/ax/internal/config"
)

// Start spawns one short-lived detached updater process when a check is due.
// Never blocks the interactive picker, never writes to the TTY, and skips
// source/dev builds unless remote auto_update_hosts are configured.
func Start(cfg config.Config) {
	if !autoTargetsConfigured(cfg, Current()) || !due(cfg, time.Now()) {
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

// StartLoop periodically triggers background update checks for long-running
// `ax serve` processes until ctx is canceled.
func StartLoop(ctx context.Context, cfg config.Config) {
	if !autoTargetsConfigured(cfg, Current()) {
		return
	}
	go func() {
		// Delay briefly so startup I/O and initial snapshot stay snappy.
		initial := time.NewTimer(5 * time.Second)
		defer initial.Stop()
		select {
		case <-ctx.Done():
			return
		case <-initial.C:
			Start(cfg)
		}
		ticker := time.NewTicker(6 * time.Hour)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if latestCfg, err := config.Load(); err == nil {
					Start(latestCfg)
				} else {
					Start(cfg)
				}
			}
		}
	}()
}

func autoTargetsConfigured(cfg config.Config, cur Info) bool {
	if offline(cfg) {
		return false
	}
	if cfg.AutoUpdateOn() && cur.Distribution == "release" && stable(cur.Version) {
		return true
	}
	for _, host := range cfg.AutoUpdateHosts {
		if strings.TrimSpace(host) != "" {
			return true
		}
	}
	return false
}

func due(cfg config.Config, now time.Time) bool {
	if offline(cfg) || (!cfg.AutoUpdateOn() && len(cfg.AutoUpdateHosts) == 0) {
		return false
	}
	checkedAt, state, ok := lastCheckTime()
	if !ok {
		return true
	}
	interval := checkInterval
	if state == "error" {
		interval = retryInterval
	}
	return now.Sub(checkedAt) >= interval
}

func Automatic() {
	cfg, err := config.Load()
	if err != nil || !due(cfg, time.Now()) {
		return
	}
	lock, err := os.OpenFile(filepath.Join(axdir.State(), "update-check.lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		axlog.Printf("automatic update: cannot open lock: %v", err)
		return
	}
	defer lock.Close()
	if axdir.Lock(lock, false) != nil || !due(cfg, time.Now()) {
		return
	}
	// Record attempt timestamp upfront so crashes or host-only runs still
	// respect the daily cadence.
	prev, _ := LoadStatus()
	prev.CheckedAt = time.Now().UTC()
	if err := SaveStatus(prev); err != nil {
		axlog.Printf("automatic update: cannot record attempt: %v", err)
		return
	}

	cur := Current()
	type autoTarget struct {
		host      string
		checkOnly bool
	}
	var targets []autoTarget
	if cfg.AutoUpdateOn() && cur.Distribution == "release" && stable(cur.Version) {
		// Standalone installs update automatically; package-managed release
		// installs (Homebrew, deb/rpm, mise) check daily so UI notices stay
		// fresh without silently invoking external package managers.
		targets = append(targets, autoTarget{host: "", checkOnly: !cur.supported()})
	}
	seenHosts := map[string]bool{}
	for _, host := range cfg.AutoUpdateHosts {
		host = strings.TrimSpace(host)
		if host != "" && !seenHosts[host] {
			seenHosts[host] = true
			targets = append(targets, autoTarget{host: host})
		}
	}
	if len(targets) == 0 {
		return
	}

	client := githubClient()
	cache := map[string][]byte{}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	for _, target := range targets {
		child, stop := context.WithTimeout(ctx, timeout)
		opt := options{
			host:      target.host,
			channel:   "stable",
			check:     target.checkOnly,
			attest:    cfg.RequireAttestation,
			automatic: true,
			cache:     cache,
		}
		r, err := run(child, client, cfg, opt)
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

func configuredSSHHosts(cfg config.Config) []config.Host {
	var out []config.Host
	seen := map[string]bool{}
	for _, h := range cfg.Hosts {
		if h.Name == "" || seen[h.Name] {
			continue
		}
		if _, ssh, err := h.TransportFields(false); err != nil || !ssh {
			continue
		}
		seen[h.Name] = true
		out = append(out, h)
	}
	return out
}
