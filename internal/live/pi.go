package live

import (
	"io"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/agentswitch-org/ax/internal/axdir"
	"github.com/google/uuid"
)

const piRouteMarker = "pi-tui/route.ts"

// PiRoute requires both Pi's report and AX's original PID + birth token.
// A launch record alone can't tell whether Pi has switched conversations.
// The caller must independently identify the foreground Pi process.
func PiRoute(pid int) (launch, active string) {
	if pid <= 0 {
		return "", ""
	}
	f, err := os.Open(axdir.StatePath("pi-tui", strconv.Itoa(pid)))
	if err != nil {
		return "", ""
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil || !st.Mode().IsRegular() {
		return "", ""
	}
	data, err := io.ReadAll(io.LimitReader(f, 74)) // two canonical UUIDs, a tab and one overflow byte
	launch, active, ok := strings.Cut(string(data), "\t")
	if err != nil || !ok || len(launch) != 36 || uuid.Validate(launch) != nil {
		return "", ""
	}
	owner := launchRecord(launch)
	if owner.PID != pid || !strings.Contains(owner.Cmd, piRouteMarker) || !Running(owner) {
		return "", ""
	}
	if age := time.Since(st.ModTime()); age < 0 || age > 6*time.Second || len(active) != 36 || uuid.Validate(active) != nil {
		return launch, ""
	}
	return launch, active
}

func stalePiLaunch(id string, e Entry) bool {
	if !strings.Contains(e.Cmd, piRouteMarker) {
		return false
	}
	launch, active := PiRoute(e.PID)
	return launch == id && active != id
}
