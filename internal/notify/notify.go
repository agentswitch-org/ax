package notify

import (
	"os"
	"os/exec"
	"strings"

	"github.com/agentswitch-org/ax/internal/axlog"
	"github.com/agentswitch-org/ax/internal/shell"
)

const (
	NeedsYou   = "needs-you"
	DoneReview = "done-review"
	RunSuccess = "run-success"
	RunFail    = "run-fail"
)

type Config struct {
	Attention string
	Events    map[string]string
}

func (c *Config) UnmarshalTOML(v any) error {
	switch x := v.(type) {
	case string:
		c.Attention = x
	case map[string]any:
		c.Events = make(map[string]string)
		for k, ev := range x {
			if s, ok := ev.(string); ok {
				c.Events[k] = s
			}
		}
	}
	return nil
}

type Event struct {
	ID      string
	State   string
	Summary string
	Name    string
	Group   string
}

func Fire(cfg Config, ev Event) {
	cmd := cfg.Events[ev.State]

	if cmd == "" && (ev.State == NeedsYou || ev.State == DoneReview) {
		cmd = cfg.Attention
	}

	switch strings.TrimSpace(cmd) {
	case "":
		return
	case "bell":

		os.Stderr.Write([]byte{'\a'})
		return
	case "tmux":
		runCmd(true, exec.Command("tmux", "display-message", "ax: "+ev.State+" "+ev.Summary))
		return
	}

	filled := strings.NewReplacer(
		"{id}", shell.Quote(ev.ID),
		"{state}", shell.Quote(ev.State),
		"{event}", shell.Quote(ev.State),
		"{summary}", shell.Quote(ev.Summary),
		"{name}", shell.Quote(ev.Name),
		"{run}", shell.Quote(ev.Group),
		"{group}", shell.Quote(ev.Group),
	).Replace(cmd)
	runCmd(false, shell.Background(filled))
}

func runCmd(wait bool, c *exec.Cmd) {
	if err := c.Start(); err != nil {
		axlog.Printf("notify: %v", err)
		return
	}
	if wait {
		c.Wait()
		return
	}
	go c.Wait()
}
