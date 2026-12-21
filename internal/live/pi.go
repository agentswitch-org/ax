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
	launch, active, fresh := PiRouteStatus(pid)
	if !fresh {
		return launch, ""
	}
	return launch, active
}

func PiRouteStatus(pid int) (launch, active string, fresh bool) {
	if pid <= 0 {
		return "", "", false
	}
	f, err := os.Open(axdir.StatePath("pi-tui", strconv.Itoa(pid)))
	if err != nil {
		return "", "", false
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil || !st.Mode().IsRegular() {
		return "", "", false
	}
	data, err := io.ReadAll(io.LimitReader(f, 74)) // two canonical UUIDs, a tab and one overflow byte
	launch, active, ok := strings.Cut(string(data), "\t")
	if err != nil || !ok || len(launch) != 36 || uuid.Validate(launch) != nil {
		return "", "", false
	}
	owner := launchRecord(launch)
	if owner.PID != pid || !strings.Contains(owner.Cmd, piRouteMarker) || !Running(owner) {
		return "", "", false
	}
	age := time.Since(st.ModTime())
	fresh = age >= 0 && age <= 6*time.Second
	if len(active) != 36 || uuid.Validate(active) != nil {
		active = ""
	}
	return launch, active, fresh
}

// PiSessionOpen is a write veto, not authority to send input or stop a PID.
// After /new the launch record remains under a different Session ID.
func PiSessionOpen(id string) bool {
	files, _ := os.ReadDir(axdir.StatePath("pi-tui"))
	for _, file := range files {
		pid, err := strconv.Atoi(file.Name())
		if err != nil || file.IsDir() {
			continue
		}
		if _, active := PiRoute(pid); active != "" && active == id {
			return true
		}
	}
	return false
}

func stalePiLaunch(id string, e Entry) bool {
	if !strings.Contains(e.Cmd, piRouteMarker) {
		return false
	}
	launch, active := PiRoute(e.PID)
	return launch == id && active != id
}
