package live

import (
	"fmt"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

func ProcessStartedAt(pid int) time.Time {
	kind, value, _ := strings.Cut(processStartToken(pid), ":")
	switch kind {
	case "darwinstart":
		var seconds, micros int64
		if _, err := fmt.Sscanf(value, "%d.%d", &seconds, &micros); err == nil {
			return time.Unix(seconds, micros*int64(time.Microsecond))
		}
	case "winfiletime":
		if nanos, err := strconv.ParseInt(value, 10, 64); err == nil {
			return time.Unix(0, nanos)
		}
	case "procstat":
		const ticksPerSecond = 100
		if ticks, err := strconv.ParseInt(value, 10, 64); err == nil && linuxBootTime() > 0 {
			return time.Unix(linuxBootTime(), ticks*int64(time.Second/ticksPerSecond))
		}
	case "pslstart":
		if started, err := time.ParseInLocation("Mon Jan _2 15:04:05 2006", value, time.Local); err == nil {
			return started
		}
	}
	return time.Time{}
}

var (
	bootTimeMu      sync.Mutex
	bootTimeCached  int64
	bootTimeChecked time.Time
)

func linuxBootTime() int64 {
	bootTimeMu.Lock()
	defer bootTimeMu.Unlock()
	if bootTimeCached > 0 && time.Since(bootTimeChecked) < time.Minute {
		return bootTimeCached
	}
	data, err := os.ReadFile("/proc/stat")
	if err != nil {
		return bootTimeCached
	}
	_, value, _ := strings.Cut(string(data), "\nbtime ")
	line, _, _ := strings.Cut(value, "\n")
	seconds, _ := strconv.ParseInt(strings.TrimSpace(line), 10, 64)
	if seconds > 0 {
		bootTimeCached = seconds
		bootTimeChecked = time.Now()
	}
	return bootTimeCached
}
