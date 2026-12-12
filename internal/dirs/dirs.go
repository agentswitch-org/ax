package dirs

import (
	"context"
	"os/exec"
	"strings"
	"time"
)

type Source interface {
	Candidates() []string
}

func New() Source { return zoxide{} }

type zoxide struct{}

func (zoxide) Candidates() []string {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "zoxide", "query", "-l").Output()
	if err != nil {
		return nil
	}
	var dirs []string
	for _, l := range strings.Split(string(out), "\n") {
		if l = strings.TrimSpace(l); l != "" {
			dirs = append(dirs, l)
		}
	}
	return dirs
}
