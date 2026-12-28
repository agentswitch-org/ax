package broker

import (
	"os"
	"strconv"
	"strings"
)

// Linux lists direct children per thread. Check the wrapper's tasks only,
// never recursively walk a client's own processes.
func foregroundChild(pid int) int {
	parent := strconv.Itoa(pid)
	root := "/proc/" + parent + "/task"
	tasks, err := os.ReadDir(root)
	if err != nil || len(tasks) == 0 {
		return -1
	}
	owner := 0
	hasChildren := false
	for _, task := range tasks {
		data, err := os.ReadFile(root + "/" + task.Name() + "/children")
		if err != nil {
			return -1
		}
		for name := range strings.FieldsSeq(string(data)) {
			child, err := strconv.Atoi(name)
			if err != nil || child <= 1 {
				return -1
			}
			fields := linuxProcStat(name)
			if len(fields) < 6 || fields[1] != parent {
				return -1
			}
			if fields[2] != parent {
				continue // Not in the wrapper's process group.
			}
			if fields[5] != parent {
				return -1
			}
			hasChildren = true
			owner = selectClient(owner, child)
			if owner < 0 {
				return -1
			}
		}
	}
	if hasChildren && owner == 0 {
		return -1
	}
	return owner
}
