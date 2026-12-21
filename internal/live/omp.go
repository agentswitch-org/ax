package live

import (
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/agentswitch-org/ax/internal/axdir"
	"github.com/google/uuid"
)

// Keep the birth record under the PID, not the launch UUID: after /new,
// resuming the original Session in another Target must not evict this owner.
func StartOMP(id string, pid int) error {
	token := processStartToken(pid)
	if token == "" {
		return fmt.Errorf("cannot verify omp process identity")
	}
	path := axdir.StatePath("omp-tui", strconv.Itoa(pid))
	_ = os.Remove(path)
	return axdir.WriteFileAtomic(path+".owner", []byte(id+"\t"+directPrefix+token), 0600)
}

func ompReport(pid int) (string, Entry) {
	if pid <= 0 {
		return "", Entry{}
	}
	path := axdir.StatePath("omp-tui", strconv.Itoa(pid))
	f, err := os.Open(path)
	if err != nil {
		return "", Entry{}
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil || !st.Mode().IsRegular() || st.Size() != 73 {
		return "", Entry{}
	}
	if age := time.Since(st.ModTime()); age < 0 || age > 6*time.Second {
		return "", Entry{}
	}
	data, err := io.ReadAll(io.LimitReader(f, 74))
	launch, active, ok := strings.Cut(string(data), "\t")
	if err != nil || !ok || len(launch) != 36 || len(active) != 36 || uuid.Validate(launch) != nil || uuid.Validate(active) != nil {
		return "", Entry{}
	}
	owner, err := os.ReadFile(path + ".owner")
	id, token, ok := strings.Cut(string(owner), "\t")
	e := Entry{PID: pid, Cmd: "omp", StartToken: token}
	if err != nil || !ok || id != launch || !Running(e) {
		return "", Entry{}
	}
	return active, e
}

// OMPOwners excludes ambiguous reports, including clients on other sockets.
func OMPOwners() map[string]Entry {
	files, _ := os.ReadDir(axdir.StatePath("omp-tui"))
	var owners map[string]Entry
	for _, file := range files {
		pid, err := strconv.Atoi(file.Name())
		if err != nil {
			continue
		}
		id, owner := ompReport(pid)
		if id == "" {
			continue
		}
		if owners == nil {
			owners = make(map[string]Entry)
		}
		if _, duplicate := owners[id]; duplicate {
			owner = Entry{}
		}
		owners[id] = owner
	}
	return owners
}
