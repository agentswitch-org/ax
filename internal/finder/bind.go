package finder

import (
	"fmt"
	"os"
	"strings"

	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/keys"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/shell"
)

func (p *picker) handleBindKey(e ev) bool {
	p.awaitingBind = false
	p.previewDirty = true
	if e.t == evCtrlC {
		return true
	}
	if b, ok := findBind(p.Config.Binds, evToKey(e)); ok {
		return p.runBind(b)
	}
	return false
}

func findBind(binds []config.Bind, key string) (config.Bind, bool) {
	for _, b := range binds {
		if b.Key != "" && keys.NormKey(b.Key) == key {
			return b, true
		}
	}
	return config.Bind{}, false
}

func (p *picker) runBind(b config.Bind) bool {
	s, _ := p.cur()
	cmd := expandBind(b.Run, s, b.File)
	if strings.TrimSpace(cmd) == "" {
		return false
	}
	p.sc.suspend()
	c := shell.Command(cmd)
	c.Stdin, c.Stdout, c.Stderr = os.Stdin, os.Stdout, os.Stderr
	runErr := c.Run()
	if err := p.sc.resume(); err != nil {
		fmt.Fprintln(os.Stderr, "ax: restore picker:", err)
		return true
	}
	p.reportError("command: ", runErr)
	p.previewDirty = true
	return false
}

func expandBind(tpl string, s session.Session, file string) string {
	file = config.ExpandHome(file)
	return strings.NewReplacer(
		"{id}", shell.QuotePosix(s.ID),
		"{run}", shell.QuotePosix(s.Group),
		"{dir}", shell.QuotePosix(s.Dir),
		"{transcript}", shell.QuotePosix(s.File),
		"{file}", shell.QuotePosix(file),
	).Replace(tpl)
}
