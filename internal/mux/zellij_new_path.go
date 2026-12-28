package mux

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/agentswitch-org/ax/internal/config"
	"github.com/google/uuid"
)

// Create the session and its first tab with a native layout. --create-background
// can find an existing session: only launch into the unique pane
// from our layout, never whichever terminal happens to be focused there.
func (z zellij) launchNewPath(owner string, a AgentPlacement, focus bool) error {
	current := os.Getenv("ZELLIJ_SESSION_NAME")
	if current == "" {
		return errors.New("run inside Zellij to create a Location")
	}
	if strings.TrimSpace(owner) == "" || strings.HasPrefix(owner, "-") || strings.ContainsAny(owner, `/\`) || strings.IndexFunc(owner, unicode.IsControl) >= 0 || strings.TrimSpace(a.Title) == "" || strings.IndexFunc(a.Title, unicode.IsControl) >= 0 {
		return errors.New("invalid Zellij session or tab name")
	}
	if err := checkNewZellijSession(owner); err != nil {
		return err
	}
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	mark := "ax-new-" + uuid.NewString()
	quote := strings.NewReplacer(`\`, `\\`, `"`, `\"`)
	layout := fmt.Sprintf("layout {\n tab name=\"%s\" {\n  pane name=\"%s\"\n }\n}\n", quote.Replace(a.Title), mark)
	ctx, cancel := context.WithTimeout(context.Background(), zellijCmdTimeout)
	defer cancel()
	create := exec.CommandContext(ctx, "zellij", "--layout-string", layout, "attach", "--create-background", owner)
	// With ZELLIJ set, --layout-string can add a tab to the caller instead.
	create.Env = slices.DeleteFunc(os.Environ(), func(kv string) bool {
		key, _, _ := strings.Cut(kv, "=")
		return key == "ZELLIJ" || key == "ZELLIJ_SESSION_NAME" || key == "ZELLIJ_PANE_ID"
	})
	create.Dir = a.Dir
	if out, err := create.CombinedOutput(); err != nil {
		return fmt.Errorf("create Zellij session: %w: %s", err, strings.TrimSpace(string(out)))
	}
	var lastErr error
	deadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) {
		panes, err := zellijPanes(owner)
		if err != nil {
			lastErr = err
		}
		for _, p := range panes {
			if !p.Plugin && !p.Exited && !p.Suppressed && p.Title == mark && p.TabName == a.Title {
				if focus {
					if err := z.Focus(owner + "/terminal_" + strconv.Itoa(p.ID)); err != nil {
						return fmt.Errorf("created Zellij Location %s / %s but could not focus it: %w", owner, a.Title, err)
					}
				}
				if a.Command == "" {
					_, err := zellijOutput(owner, "action", "rename-pane", "--pane-id", strconv.Itoa(p.ID), "--", a.Title)
					return err
				}
				return launchZellijPane(owner, p, a, cfg)
			}
		}
		time.Sleep(40 * time.Millisecond)
	}
	return errors.Join(fmt.Errorf("Zellij could not verify the new Location %s / %s. No command launched", owner, a.Title), lastErr)
}

func checkNewZellijSession(owner string) error {
	list, err := zellijOutput("", "list-sessions", "--short", "--no-formatting")
	if err != nil {
		return err
	}
	if slices.Contains(strings.Split(list, "\n"), owner) {
		return fmt.Errorf("Zellij session %q already exists", owner)
	}
	return nil
}
