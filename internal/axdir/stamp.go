package axdir

import "time"

// FileStamp captures filesystem identity and timestamps for cache validation
// without relying on wall-clock TTLs.
type FileStamp struct {
	Dev       uint64
	Ino       uint64
	Size      int64
	MTimeSec  int64
	MTimeNsec int64
	CTimeSec  int64
	CTimeNsec int64
	IsDir     bool
	IsReg     bool
	HasCTime  bool
	Valid     bool
}

const coarseStampSlack = 2 * time.Second

// StampSubsecSlack returns the sub-second settle window for the current OS.
func StampSubsecSlack() time.Duration { return subsecStampSlack }

func (s FileStamp) MTimeNano() int64 {
	return s.MTimeSec*1e9 + s.MTimeNsec
}

func (s FileStamp) MTime() time.Time {
	return time.Unix(s.MTimeSec, s.MTimeNsec)
}

// SettledAt reports whether readStart (captured before stating and reading)
// is far enough past the file's timestamps that a subsequent edit cannot land
// in the same filesystem timestamp tick. A restored mtime is never proof
// of unchanged content without a filesystem change time.
func (s FileStamp) SettledAt(readStart time.Time) bool {
	if !s.Valid || !s.HasCTime {
		return false
	}
	ts := s.MTime()
	if c := time.Unix(s.CTimeSec, s.CTimeNsec); c.After(ts) {
		ts = c
	}
	slack := subsecStampSlack
	if s.CTimeNsec == 0 {
		slack = coarseStampSlack
	}
	return readStart.Sub(ts) >= slack
}
