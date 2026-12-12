package app

import (
	"context"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/agentswitch-org/ax/internal/session"
)

func muxTargetFor(labels []string, muxGroup string) string {
	switch muxGroup {
	case "", "off":
		return ""
	default:
		return session.LabelValue(labels, muxGroup)
	}
}

func seedProjectLabel(labels []string, dir string) []string {
	if session.LabelValue(labels, "project") != "" {
		return labels
	}
	if p := deriveProject(dir); p != "" {
		labels = session.EditLabels(labels, "project="+p)
	}
	return labels
}

var (
	projectCacheMu sync.Mutex
	projectCache   = map[string]string{}
)

func deriveProject(dir string) string {
	clean := ""
	if dir != "" {
		clean = filepath.Clean(dir)
		projectCacheMu.Lock()
		if p, ok := projectCache[clean]; ok {
			projectCacheMu.Unlock()
			return p
		}
		projectCacheMu.Unlock()
	}
	var res string
	if url := gitOutput(dir, "remote", "get-url", "origin"); url != "" {
		res = repoNameFromURL(url)
	}
	if res == "" {
		if top := gitOutput(dir, "rev-parse", "--show-toplevel"); top != "" {
			res = filepath.Base(top)
		} else if dir != "" {
			res = filepath.Base(dir)
		}
	}
	if clean != "" {
		projectCacheMu.Lock()
		if len(projectCache) >= 256 {
			clear(projectCache)
		}
		projectCache[clean] = res
		projectCacheMu.Unlock()
	}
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
