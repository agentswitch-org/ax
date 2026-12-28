package service

import (
	"context"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/session"
)

// MuxGroup resolves a label key, never a literal destination. Only new
// Sessions supply a directory to seed a missing project label.
func MuxGroup(key string, labels []string, newDir string) string {
	if key == "" || key == "off" {
		return ""
	}
	group := session.LabelValue(labels, key)
	if group == "" && key == "project" && newDir != "" {
		return deriveProject(newDir)
	}
	return group
}

func launchTarget(m mux.Multiplexer, cfg config.Config, target string, labels []string, newDir string, focus bool) (string, error) {
	if target == "" {
		target = MuxGroup(cfg.MuxGroup, labels, newDir)
		if focus {
			target = mux.CallerTarget(m, cfg, target)
		}
	}
	return mux.ResolveLaunchTarget(m, cfg, target)
}

var (
	projectCacheMu sync.Mutex
	projectCache   = map[string]string{}
)

func deriveProject(dir string) string {
	clean := filepath.Clean(dir)
	projectCacheMu.Lock()
	p, cached := projectCache[clean]
	projectCacheMu.Unlock()
	if cached {
		return p
	}
	var res string
	if url := gitOutput(dir, "remote", "get-url", "origin"); url != "" {
		res = repoNameFromURL(url)
	}
	if res == "" {
		if top := gitOutput(dir, "rev-parse", "--show-toplevel"); top != "" {
			res = filepath.Base(top)
		} else {
			res = filepath.Base(dir)
		}
	}
	projectCacheMu.Lock()
	if len(projectCache) >= 256 {
		clear(projectCache)
	}
	projectCache[clean] = res
	projectCacheMu.Unlock()
	return res
}

func gitOutput(dir string, args ...string) string {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "git", append([]string{"-C", dir}, args...)...).Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

func repoNameFromURL(url string) string {
	url = strings.TrimRight(url, "/")
	url = strings.TrimSuffix(url, ".git")
	if i := strings.LastIndexAny(url, "/:"); i >= 0 && i+1 < len(url) {
		return url[i+1:]
	}
	return url
}
