package dirs

import (
	"os/exec"
	"strings"
)

type Source interface {
	Candidates() []string
}

func New() Source { return zoxide{} }

type zoxide struct{}

func (zoxide) Candidates() []string {
	out, err := exec.Command("zoxide", "query", "-l").Output()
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
