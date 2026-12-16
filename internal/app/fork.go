package app

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/convert"
	"github.com/agentswitch-org/ax/internal/finder"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/service"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/view"
)

func (a App) forkSession(cfg config.Config, choice finder.Choice) error {
	if len(choice.Picked) != 1 {
		return fmt.Errorf("fork requires a single selected session")
	}
	src := choice.Picked[0]
	srcHost := cmp.Or(src.Host, "local")

	hosts := []string{"local"}
	for _, h := range choice.Hosts {
		if h.Name != "" && h.Name != "local" && (h.State == view.HostOnline || h.State == view.HostPending) && !slices.Contains(hosts, h.Name) {
			hosts = append(hosts, h.Name)
		}
	}
	if slices.Contains(hosts, srcHost) {
		hosts = slices.DeleteFunc(hosts, func(n string) bool { return n == srcHost })
		hosts = append([]string{srcHost}, hosts...)
	}
	destHost := srcHost
	if len(hosts) > 1 {
		chosen, _, err := a.find.Choose("Fork host ❯ ", "enter: destination machine   esc: cancel", hosts, nil)
		if err != nil {
			return err
		}
		if chosen == "" {
			return context.Canceled
		}
		destHost = chosen
	}

	var harnesses []string
	if destHost != "local" {
		if hCfg, ok := hostsByName(cfg.Hosts)[destHost]; ok {
			if rep, st, _ := fetchHostReportFn(hCfg); st == view.HostOnline && len(rep.Capability.Harnesses) > 0 {
				for _, name := range rep.Capability.Harnesses {
					lo := strings.ToLower(strings.TrimSpace(name))
					if lo == "" || lo == "shell" || lo == "grok" || lo == "opencode" {
						continue
					}
					if !slices.Contains(harnesses, name) {
						harnesses = append(harnesses, name)
					}
				}
			}
		}
	}
	if len(harnesses) == 0 {
		for _, h := range cfg.Harnesses {
			if convert.SupportsWrite(h.Format) && !slices.Contains(harnesses, h.Name) {
				harnesses = append(harnesses, h.Name)
			}
		}
	}
	if len(harnesses) == 0 {
		return fmt.Errorf("no writable harnesses configured for fork")
	}
	if slices.Contains(harnesses, src.Harness) {
		harnesses = slices.DeleteFunc(harnesses, func(n string) bool { return n == src.Harness })
		harnesses = append([]string{src.Harness}, harnesses...)
	}
	dstHarness, _, err := a.find.Choose("Fork harness ❯ ", "enter: destination harness   esc: cancel", harnesses, nil)
	if err != nil {
		return err
	}
	if dstHarness == "" {
		return context.Canceled
	}

	var dstDir string
	if destHost == "local" {
		cands := a.candidateDirs(cfg, dstHarness)
		if srcHost == "local" && src.Dir != "" && config.DirExists(src.Dir) {
			cands = slices.DeleteFunc(cands, func(d string) bool { return d == src.Dir })
			cands = append([]string{src.Dir}, cands...)
		}
		sel, _, err := a.find.ChooseDir("Fork dir ❯ ", "enter: use directory   type / or ~ to browse", func(q string) []string { return browseDirs(q, cands) }, nil)
		if err != nil {
			return err
		}
		if sel == "" {
			return context.Canceled
		}
		dstDir = config.ExpandHome(sel)
	} else {
		defDir := ""
		if destHost == srcHost {
			defDir = src.Dir
		}
		entered, err := a.find.Prompt("Fork directory on "+destHost, defDir)
		if err != nil {
			return err
		}
		dstDir = strings.TrimSpace(entered)
		if dstDir == "" {
			return context.Canceled
		}
	}

	const (
		defaultModelChoice = "(harness default)"
		customModelChoice  = "Custom model..."
	)
	var seenModels []string
	for _, s := range choice.Sessions {
		if s.Harness == dstHarness && s.Model != "" && !slices.Contains(seenModels, s.Model) {
			seenModels = append(seenModels, s.Model)
		}
	}
	if dstHarness == src.Harness && src.Model != "" {
		seenModels = slices.DeleteFunc(seenModels, func(m string) bool { return m == src.Model })
		seenModels = append([]string{src.Model}, seenModels...)
	}
	modelItems := make([]string, 0, len(seenModels)+2)
	modelItems = append(modelItems, defaultModelChoice)
	modelItems = append(modelItems, seenModels...)
	modelItems = append(modelItems, customModelChoice)
	pickedModel, _, err := a.find.Choose("Fork model ❯ ", "enter: choose model   esc: cancel", modelItems, nil)
	if err != nil {
		return err
	}
	if pickedModel == "" {
		return context.Canceled
	}
	dstModel := ""
	if pickedModel == customModelChoice {
		entered, err := a.find.Prompt("Model ID for "+dstHarness, src.Model)
		if err != nil {
			return err
		}
		dstModel = strings.TrimSpace(entered)
	} else if pickedModel != defaultModelChoice {
		dstModel = pickedModel
	}

	defaultName := strings.TrimSpace(cmp.Or(src.Name, src.Title))
	if defaultName != "" && !strings.HasSuffix(defaultName, "(fork)") {
		defaultName += " (fork)"
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	launch := true
	resolvedMux := a.mux
	if destHost == "local" && (resolvedMux == nil || !resolvedMux.Active()) {
		resolvedMux = mux.EnsureForLaunch(a.mux, cfg)
	}
	svc := service.New(service.Options{
		Mux: resolvedMux,
		SetPermissions: func(_ context.Context, c config.Config, mx mux.Multiplexer, s session.Session, mode string) error {
			return SetSessionPermissions(c, mx, s, mode)
		},
	})
	res, err := svc.Fork(ctx, service.ForkOptions{
		ID:       session.Key(src),
		DestHost: destHost,
		Harness:  dstHarness,
		Dir:      dstDir,
		Model:    dstModel,
		Name:     defaultName,
		Launch:   &launch,
		Focus:    true,
	})
	if err != nil {
		return err
	}
	if res.LaunchError != "" {
		return fmt.Errorf("forked %s, but launch failed: %s", res.Key, res.LaunchError)
	}
	if destHost != "local" {
		if h, ok := hostsByName(cfg.Hosts)[destHost]; ok {
			cmd, cErr := remoteInteractiveCommand(h, "attach", res.ID)
			if cErr == nil {
				if muxHasWindows(a.mux) {
					title := destHost + "-" + dstHarness
					return a.mux.Open("", title, holdRemoteLaunchFailure(cmd), "", "", true)
				}
				execRemoteAttachFn(cmd)
			}
		}
	}
	return nil
}
