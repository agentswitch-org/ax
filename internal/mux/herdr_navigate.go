package mux

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

var navigatorEditor = regexp.MustCompile(`(?i)^g?(view|l?n?vim?x?|fzf)(diff)?$`)

func NavigateHerdr(key, direction string) error {
	k, ok := map[string]string{"C-h": "ctrl+h", "C-j": "ctrl+j", "C-k": "ctrl+k", "C-l": "ctrl+l", "C-Left": "ctrl+left", "C-Right": "ctrl+right"}[key]
	dir, okDir := map[string]string{"L": "left", "D": "down", "U": "up", "R": "right"}[direction]
	if !ok || !okDir {
		return errors.New("unknown navigator binding")
	}
	h := currentHerdr()
	pane := os.Getenv("HERDR_ACTIVE_PANE_ID")
	if pane == "" {
		return errors.New("Herdr did not supply the active pane")
	}
	processes, err := h.processInfo(pane)
	if err != nil {
		return err
	}
	for _, proc := range processes.Processes {
		if navigatorEditor.MatchString(filepath.Base(proc.Name)) {
			return h.call("pane.send_keys", herdrParams{"pane_id": pane, "keys": []string{k}}, nil)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "herdr", "pane", "focus", "--pane", pane, "--direction", dir).CombinedOutput()
	if err != nil {
		return fmt.Errorf("Herdr pane focus: %w: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}
