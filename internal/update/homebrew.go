package update

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"strings"
)

func brewCaskName(managedBy string) string {
	if managedBy == "homebrew-rc" {
		return "agentswitch-org/ax/ax-rc"
	}
	return "agentswitch-org/ax/ax"
}

var runBrewUpgrade = func(ctx context.Context, cask string, progress io.Writer) error {
	brewPath, err := exec.LookPath("brew")
	if err != nil {
		return fmt.Errorf("brew not found in PATH; run brew upgrade --cask %s", cask)
	}
	cmd := exec.CommandContext(ctx, brewPath, "upgrade", "--cask", cask)
	var out bytes.Buffer
	if progress != nil {
		cmd.Stdout = progress
		cmd.Stderr = progress
	} else {
		cmd.Stdout = &out
		cmd.Stderr = &out
	}
	if err := cmd.Run(); err != nil {
		detail := strings.TrimSpace(out.String())
		if detail != "" {
			return fmt.Errorf("brew upgrade --cask %s failed: %s", cask, detail)
		}
		return fmt.Errorf("brew upgrade --cask %s failed: %w", cask, err)
	}
	return nil
}

var probeLocalAX = func(ctx context.Context) (Info, error) {
	axPath, err := exec.LookPath("ax")
	if err != nil {
		return Info{}, err
	}
	out, err := exec.CommandContext(ctx, axPath, "version", "--json").Output()
	if err != nil {
		return Info{}, err
	}
	var i Info
	if err := json.Unmarshal(out, &i); err != nil || i.Version == "" {
		return Info{}, errors.New("could not read updated ax version")
	}
	return i, nil
}
