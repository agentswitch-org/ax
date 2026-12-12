package app

import (
	"cmp"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/shell"
	"github.com/agentswitch-org/ax/internal/view"
)

func (a App) configStores(_ []string) {
	cfg, err := config.Load()
	exitOnError(err, 1, "ax config stores:")

	if config.InWSL() {
		fmt.Printf("running in WSL; Windows stores are auto-indexed under %s\n", config.MountRoot())
	}

	w := tabwriter.NewWriter(os.Stdout, 0, 2, 2, ' ', 0)
	fmt.Fprintln(w, "HARNESS\tROLE\tSOURCE\tMATCHES\tNEWEST\tPATH")
	for _, h := range cfg.Harnesses {
		stores := h.EffectiveStores()
		if len(stores) == 0 {
			fmt.Fprintf(w, "%s\t-\t-\t-\t-\t(no store configured)\n", h.Name)
			continue
		}
		for _, st := range stores {
			role := "secondary"
			if st.Primary {
				role = "primary"
			}
			role = cmp.Or(st.Label, role)
			n, newest := countStore(st)
			path := cmp.Or(st.Glob, st.DB)
			fmt.Fprintf(w, "%s\t%s\t%s\t%d\t%s\t%s\n", h.Name, role, st.Source, n, ageOrDash(newest), path)
		}
	}
	w.Flush()

	warnInteropHarnesses(cfg)
}

func countStore(st config.Store) (int, time.Time) {
	if st.DB != "" {
		if fi, err := os.Stat(st.DB); err == nil {
			return 1, fi.ModTime()
		}
		return 0, time.Time{}
	}
	matches, _ := filepath.Glob(st.Glob)
	var newest time.Time
	for _, m := range matches {
		if fi, err := os.Stat(m); err == nil && fi.ModTime().After(newest) {
			newest = fi.ModTime()
		}
	}
	return len(matches), newest
}

func warnInteropHarnesses(cfg config.Config) {
	root := config.MountRoot()
	if root == "" {
		return
	}
	for _, h := range cfg.Harnesses {
		exe := h.Name
		if len(h.LaunchArgv) > 0 && h.LaunchArgv[0] != "" {
			exe = h.LaunchArgv[0]
		} else if cmds, err := shell.Commands(h.Launch); err == nil && len(cmds) > 0 && len(cmds[len(cmds)-1]) > 0 && cmds[len(cmds)-1][0] != "" {
			exe = cmds[len(cmds)-1][0]
		}
		p, err := exec.LookPath(exe)
		if err != nil {
			continue
		}
		if abs, err := filepath.Abs(p); err == nil {
			p = abs
		}
		if strings.HasPrefix(p, root) {
			fmt.Fprintf(os.Stderr, "note: %q resolves to a Windows binary through interop (%s); its sessions file in the Windows store and show with a ·win badge. Install the native Linux %s in WSL for same-store resume.\n", h.Name, p, exe)
		}
	}
}

func ageOrDash(t time.Time) string {
	if t.IsZero() {
		return "-"
	}
	if age := view.Age(t); age != "now" {
		return age
	}
	return "just now"
}
