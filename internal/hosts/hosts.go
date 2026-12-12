package hosts

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode"

	"github.com/agentswitch-org/ax/internal/axdir"
	"github.com/agentswitch-org/ax/internal/config"
)

const Fresh = 5 * time.Minute

type Record struct {
	Name      string    `json:"name"`
	Transport string    `json:"transport"`
	Ax        string    `json:"ax,omitempty"`
	Shell     string    `json:"shell,omitempty"`
	Updated   time.Time `json:"updated"`
}

func ValidateName(name string) error {
	if name == "" || name == "." || name == ".." || !filepath.IsLocal(name) || strings.ContainsAny(name, "/\\\x00") || strings.IndexFunc(name, unicode.IsControl) >= 0 {
		return fmt.Errorf("invalid host name %q", name)
	}
	return nil
}

func dir() string { return axdir.State("hosts") }

func path(name string) string { return filepath.Join(dir(), name+".json") }

func Register(r Record) error {
	if err := ValidateName(r.Name); err != nil {
		return err
	}
	r.Updated = time.Now()
	return axdir.WriteJSON(path(r.Name), r)
}

func Deregister(name string) {
	if ValidateName(name) != nil {
		return
	}
	os.Remove(path(name))
}

func List() []config.Host {
	es, err := os.ReadDir(dir())
	if err != nil {
		return nil
	}
	var out []config.Host
	for _, e := range es {
		if !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		p := filepath.Join(dir(), e.Name())
		var r Record
		if axdir.ReadJSON(p, &r) != nil || r.Name == "" {
			continue
		}
		if time.Since(r.Updated) > Fresh {
			os.Remove(p)
			continue
		}
		out = append(out, config.Host{Name: r.Name, Transport: r.Transport, Ax: r.Ax, Shell: r.Shell})
	}
	return out
}

func Merge(static []config.Host) []config.Host {
	seen := map[string]bool{}
	out := append([]config.Host{}, static...)
	for _, h := range static {
		seen[h.Name] = true
	}
	for _, h := range List() {
		if !seen[h.Name] {
			out = append(out, h)
		}
	}
	return out
}
