package app

import (
	"cmp"
	"context"
	"fmt"
	"os"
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

	var (
		hostCheck service.HostCheckResult
		harnesses []string
	)
	if destHost != "local" {
		checkCtx, checkCancel := context.WithTimeout(context.Background(), 10*time.Second)
		hc, cErr := svc.CheckHost(checkCtx, destHost)
		checkCancel()
		if cErr != nil {
			return cErr
		}
		if !hc.Online {
			return fmt.Errorf("host %q is offline: %s", destHost, cmp.Or(hc.Error, "unreachable"))
		}
		hostCheck = hc
		for _, name := range hostCheck.Harnesses {
			lo := strings.ToLower(strings.TrimSpace(name))
			if lo == "" || lo == "shell" || lo == "grok" || lo == "opencode" {
				continue
			}
			if !slices.Contains(harnesses, name) {
				harnesses = append(harnesses, name)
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
		remoteBase := remoteForkDirCandidates(destHost, srcHost, src.Dir, dstHarness, hostCheck, choice.Sessions)
		remoteCache := map[string][]string{}
		if homeRes, hErr := browseRemoteHostDirsTimeout(svc, destHost, "~"); hErr == nil && homeRes.Online {
			var homeEntries []string
			if homeRes.Exists && homeRes.Prefix != "" {
				homeEntries = append(homeEntries, homeRes.Prefix)
			}
			homeEntries = append(homeEntries, homeRes.Dirs...)
			remoteCache["~/"] = homeEntries
			if homeRes.Home != "" {
				remoteCache[strings.TrimRight(homeRes.Home, "/")+"/"] = homeEntries
			}
			for _, d := range homeEntries {
				if d != "" && !slices.Contains(remoteBase, d) {
					remoteBase = append(remoteBase, d)
				}
			}
		}
		sel, _, err := a.find.ChooseDir(
			"Fork dir ("+destHost+") ❯ ",
			"enter: use directory   type / or ~ to browse",
			func(q string) []string {
				return browseRemoteForkDirs(q, remoteBase, remoteCache, func(prefix string) []string {
					res, bErr := browseRemoteHostDirsTimeout(svc, destHost, prefix)
					if bErr != nil || !res.Online {
						return nil
					}
					var items []string
					if res.Exists && res.Prefix != "" {
						items = append(items, res.Prefix)
					}
					items = append(items, res.Dirs...)
					return items
				})
			},
			nil,
		)
		if err != nil {
			return err
		}
		dstDir = strings.TrimSpace(sel)
		if dstDir == "" {
			return context.Canceled
		}
	}

	const (
		defaultModelChoice = "(harness default)"
		customModelChoice  = "Custom model..."
	)
	sameHostAndHarness := destHost == srcHost && dstHarness == src.Harness
	seenModels := forkModelCandidates(destHost, dstHarness, src, sameHostAndHarness, hostCheck, choice.Sessions)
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
		initial := ""
		if sameHostAndHarness && isRealForkModel(src.Model) {
			initial = src.Model
		}
		entered, err := a.find.Prompt("Model ID for "+dstHarness, initial)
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
			if muxHasWindows(a.mux) {
				cmd, cErr := remoteInteractiveCommandResolved(h, "attach", res.ID)
				if cErr == nil {
					dir := ""
					if mux.HostTransportUsesRelativePaths(h) {
						wd, wdErr := os.Getwd()
						if wdErr != nil || wd == "" {
							return fmt.Errorf("resolve working directory for remote host %q: %w", destHost, wdErr)
						}
						dir = wd
					}
					title := destHost + "-" + dstHarness
					return a.mux.Open(dir, title, holdRemoteLaunchFailure(cmd), "", "", true)
				}
			} else if cmd, cErr := remoteInteractiveCommand(h, "attach", res.ID); cErr == nil {
				execRemoteAttachFn(cmd)
			}
		}
	}
	return nil
}

func isRealForkModel(model string) bool {
	switch strings.ToLower(strings.TrimSpace(model)) {
	case "", "unknown", "ax-import", "?":
		return false
	default:
		return true
	}
}

func forkModelCandidates(destHost, dstHarness string, src session.Session, sameHostAndHarness bool, hostCheck service.HostCheckResult, sessions []session.Session) []string {
	var out []string
	add := func(m string) {
		m = strings.TrimSpace(m)
		if isRealForkModel(m) && !slices.Contains(out, m) {
			out = append(out, m)
		}
	}
	if sameHostAndHarness {
		add(src.Model)
	}
	for _, m := range hostCheck.RecentModelsByHarness[dstHarness] {
		add(m)
	}
	for _, s := range sessions {
		if cmp.Or(s.Host, "local") == destHost && s.Harness == dstHarness {
			add(s.Model)
		}
	}
	return out
}

func remoteForkDirCandidates(destHost, srcHost, srcDir, dstHarness string, hostCheck service.HostCheckResult, sessions []session.Session) []string {
	var out []string
	add := func(d string) {
		d = strings.TrimSpace(d)
		if d != "" && !slices.Contains(out, d) {
			out = append(out, d)
		}
	}
	if destHost == srcHost {
		add(srcDir)
	}
	for _, d := range hostCheck.RecentDirsByHarness[dstHarness] {
		add(d)
	}
	for _, s := range sessions {
		if s.Host == destHost && s.Harness == dstHarness {
			add(s.Dir)
		}
	}
	add(hostCheck.Home)
	for _, d := range hostCheck.RecentDirs {
		add(d)
	}
	for _, s := range sessions {
		if s.Host == destHost {
			add(s.Dir)
		}
	}
	return out
}

func browseRemoteHostDirsTimeout(svc *service.Service, host, prefix string) (service.HostDirsResult, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return svc.BrowseHostDirs(ctx, host, prefix)
}

func browseRemoteForkDirs(query string, base []string, cache map[string][]string, fetch func(prefix string) []string) []string {
	out := append([]string{}, base...)
	q := strings.TrimSpace(query)
	prefix, leaf, ok := browsePrefix(q)
	if !ok {
		return out
	}
	entries, seen := cache[prefix]
	if !seen && fetch != nil {
		entries = fetch(prefix)
		cache[prefix] = entries
	}
	for _, d := range entries {
		if d != "" && !slices.Contains(out, d) {
			out = append(out, d)
		}
	}
	if q != "" && leaf == "" && !slices.Contains(out, q) {
		out = append([]string{q}, out...)
	} else if q != "" && !slices.Contains(out, q) && (strings.HasPrefix(q, "/") || strings.HasPrefix(q, "~")) {
		out = append(out, q)
	}
	return out
}
