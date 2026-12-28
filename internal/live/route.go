package live

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/agentswitch-org/ax/internal/axdir"
)

func startRoute(format, id string, pid int) error {
	if !isUUID(id) {
		return fmt.Errorf("invalid %s launch ID", format)
	}
	token := processStartToken(pid)
	if token == "" {
		return fmt.Errorf("cannot verify %s process identity", format)
	}
	path := filepath.Join(axdir.State(format+"-tui"), strconv.Itoa(pid))
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return axdir.WriteFileAtomic(path+".owner", []byte(id+"\t"+directPrefix+token), 0600)
}

type routeReport struct {
	launch, active string
	owner          Entry
	fresh          bool
}

// The extensions atomically publish launch UUID, tab and active UUID. Pi
// also publishes a blank active ID before switching. Distinguish that veto
// (and invalid or stale evidence) from a first report not yet published.
func readRoute(format string, pid int) (routeReport, bool) {
	if pid <= 0 {
		return routeReport{}, false
	}
	path := axdir.StatePath(format+"-tui", strconv.Itoa(pid))
	f, err := os.Open(path)
	if err != nil {
		return routeReport{}, !errors.Is(err, os.ErrNotExist)
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil || !st.Mode().IsRegular() {
		return routeReport{}, true
	}
	data, err := io.ReadAll(io.LimitReader(f, 74))
	launch, active, ok := strings.Cut(string(data), "\t")
	if err != nil || !ok || !isUUID(launch) {
		return routeReport{}, true
	}
	birth, err := os.ReadFile(path + ".owner")
	id, token, ok := strings.Cut(string(birth), "\t")
	owner := Entry{PID: pid, Cmd: format, StartToken: token, RouteFormat: format}
	if err != nil || !ok || id != launch || !Running(owner) {
		// Direct Pi launches predate PID-scoped markers. Match the complete
		// original evidence even if this PID has since been recycled.
		if format != "pi" {
			return routeReport{}, true
		}
		owner = launchRecord(launch)
		if owner.PID != pid || owner.RouteFormat != "pi" || !Running(owner) {
			return routeReport{}, true
		}
	}
	age := time.Since(st.ModTime())
	if !isUUID(active) {
		active = ""
	}
	return routeReport{launch, active, owner, age >= 0 && age <= 6*time.Second}, true
}
