package live

import (
	"os"
	"strconv"

	"github.com/agentswitch-org/ax/internal/axdir"
)

const piRouteMarker = "pi-tui/route.ts"

// StartPi binds a managed extension to its process, not a static Session.
// In particular it must not register the launch ID as a direct kill target.
func StartPi(id string, pid int) error {
	return startRoute("pi", id, pid)
}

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
	r, _ := readRoute("pi", pid)
	return r.launch, r.active, r.fresh
}

// PiSessionOpen is a write veto, not authority to send input or stop a PID.
// After /new the launch record remains under a different Session ID.
func PiSessionOpen(id string) bool {
	return piSessionOpenExcept(id, 0)
}

func piSessionOpenExcept(id string, except int) bool {
	files, _ := os.ReadDir(axdir.StatePath("pi-tui"))
	for _, file := range files {
		pid, err := strconv.Atoi(file.Name())
		if err != nil || file.IsDir() || pid == except {
			continue
		}
		if _, active := PiRoute(pid); active != "" && active == id {
			return true
		}
	}
	return false
}

func stalePiLaunch(id string, e Entry) bool {
	if e.RouteFormat != "pi" {
		return false
	}
	launch, active := PiRoute(e.PID)
	return launch == id && active != id
}
