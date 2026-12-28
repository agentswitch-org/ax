package axdir

import (
	"testing"
	"time"
)

func TestFileStampSettledAt(t *testing.T) {
	base := time.Date(2026, 6, 1, 12, 0, 0, 123456789, time.UTC)
	subsec := FileStamp{
		MTimeSec:  base.Unix(),
		MTimeNsec: int64(base.Nanosecond()),
		CTimeSec:  base.Unix(),
		CTimeNsec: int64(base.Nanosecond()),
		HasCTime:  true,
		Valid:     true,
	}
	if subsec.SettledAt(base) {
		t.Fatal("same-instant stamp must not be settled")
	}
	if subsec.SettledAt(base.Add(subsecStampSlack - time.Nanosecond)) {
		t.Fatal("stamp within subsec slack must not be settled")
	}
	if !subsec.SettledAt(base.Add(subsecStampSlack)) {
		t.Fatal("stamp at subsec slack should be settled")
	}
	if subsec.SettledAt(base.Add(-time.Second)) {
		t.Fatal("clock backward / future stamp must not be settled")
	}

	coarseBase := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	coarse := FileStamp{
		MTimeSec:  coarseBase.Unix(),
		MTimeNsec: 0,
		CTimeSec:  coarseBase.Unix(),
		CTimeNsec: 0,
		HasCTime:  true,
		Valid:     true,
	}
	if coarse.SettledAt(coarseBase.Add(500 * time.Millisecond)) {
		t.Fatal("coarse stamp must not settle before 2s slack")
	}
	if !coarse.SettledAt(coarseBase.Add(coarseStampSlack)) {
		t.Fatal("coarse stamp should settle at 2s slack")
	}

	futureMTime := subsec
	futureMTime.MTimeSec = base.Add(10 * time.Second).Unix()
	if futureMTime.SettledAt(base.Add(time.Second)) {
		t.Fatal("future mtime must not be settled")
	}

	weak := subsec
	weak.HasCTime = false
	if weak.SettledAt(base.Add(time.Hour)) {
		t.Fatal("mtime alone must never authorize a cache hit")
	}
	if (FileStamp{}).SettledAt(base.Add(time.Hour)) {
		t.Fatal("invalid stamp must not be settled")
	}
}
