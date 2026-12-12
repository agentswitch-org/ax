package axlog

import (
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/agentswitch-org/ax/internal/axdir"
)

const maxSize = 1 << 20

var mu sync.Mutex

func Path() string { return filepath.Join(axdir.State(), "log") }

func Printf(format string, args ...any) {
	mu.Lock()
	defer mu.Unlock()
	p := Path()
	if fi, err := os.Stat(p); err == nil && fi.Size() > maxSize {
		_ = os.Remove(p + ".1")
		_ = os.Rename(p, p+".1")
	}
	f, err := os.OpenFile(p, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return
	}
	defer f.Close()
	fmt.Fprintf(f, "%s %s\n", time.Now().Format("2006-01-02 15:04:05"), fmt.Sprintf(format, args...))
}

func Dump() []byte {
	mu.Lock()
	defer mu.Unlock()
	var out []byte
	for _, p := range []string{Path() + ".1", Path()} {
		if data, err := os.ReadFile(p); err == nil {
			out = append(out, data...)
		}
	}
	return out
}
