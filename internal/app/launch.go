package app

import (
	"os/exec"
	"path/filepath"
	"strings"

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

func deriveProject(dir string) string {
	if url := gitOutput(dir, "remote", "get-url", "origin"); url != "" {
		if name := repoNameFromURL(url); name != "" {
			return name
		}
	}
	if top := gitOutput(dir, "rev-parse", "--show-toplevel"); top != "" {
		return filepath.Base(top)
	}
	if dir != "" {
		return filepath.Base(dir)
	}
	return ""
}

func gitOutput(dir string, args ...string) string {
	out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).Output()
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
