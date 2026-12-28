package session

import (
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/agentswitch-org/ax/internal/axdir"
	"github.com/agentswitch-org/ax/internal/config"
)

type transcriptFile struct {
	path         string
	piFamily     string
	usageMTime   int64
	usageSize    int64
	updatesMTime int64
	updatesSize  int64
	byteOffset   int64
	headHash     uint64
	hasActivity  bool
	unknownCost  bool
	lastMsgID    string
	lastMsgTok   NormTokens
	info         os.FileInfo
	cached       bool
	sess         *Session
}

type scannedMiss struct {
	piFamily     string
	updatesMTime int64
	updatesSize  int64
	usageMTime   int64
	usageSize    int64
	byteOffset   int64
	headHash     uint64
	hasActivity  bool
	unknownCost  bool
	lastMsgID    string
	lastMsgTok   NormTokens
}

type scannedTranscript struct {
	path     string
	mtime    int64
	size     int64
	sess     Session
	miss     *scannedMiss
	newStamp *transcriptStamp
	cached   bool
	hasSess  bool
}

func scanTranscriptFiles(h config.Harness, store config.Store, re *regexp.Regexp, idIdx int, cache map[string]cacheEntry, stamps map[string]transcriptStamp, readStart time.Time) []scannedTranscript {
	paths, _ := filepath.Glob(store.Glob)
	if len(paths) == 0 {
		return nil
	}
	// A shell and a long-lived connector can disagree on PI_CODING_AGENT_DIR.
	// Never infer a file's native format from a prior reader's selection.
	mainStore := strings.HasSuffix(filepath.ToSlash(store.Glob), "/sessions/*/*.jsonl")
	checkFamily := (h.Format == "pi" || h.Format == "omp") && (mainStore || store.Source == "env:PI_CODING_AGENT_DIR")
	files := make([]scannedTranscript, len(paths))
	processOne := func(i int) {
		path := paths[i]
		dst := &files[i]
		scanTranscriptInto(h, path, checkFamily, cache, stamps, readStart, dst)
		if !dst.hasSess {
			return
		}
		if checkFamily && dst.miss != nil {
			dst.miss.piFamily = h.Format
		}
		if dst.sess.ID == "" {
			if re == nil || idIdx < 0 {
				dst.hasSess = false
				return
			}
			m := re.FindStringSubmatch(filepath.ToSlash(path))
			if m == nil || idIdx >= len(m) {
				dst.hasSess = false
				return
			}
			dst.sess.ID = m[idIdx]
		}
		if axdir.ValidateSessionID(dst.sess.ID) != nil {
			dst.hasSess = false
		}
	}
	if len(paths) < 16 {
		for i := range paths {
			processOne(i)
		}
		return files
	}
	var next atomic.Int64
	var workers sync.WaitGroup
	for range min(4, runtime.GOMAXPROCS(0), len(paths)) {
		workers.Go(func() {
			for i := int(next.Add(1) - 1); i < len(paths); i = int(next.Add(1) - 1) {
				processOne(i)
			}
		})
	}
	workers.Wait()
	return files
}

func scanTranscriptInto(h config.Harness, path string, checkFamily bool, cache map[string]cacheEntry, stamps map[string]transcriptStamp, readStart time.Time, dst *scannedTranscript) {
	st, err := axdir.StatPath(path)
	if err != nil || st.IsDir {
		return
	}
	mtime := st.MTimeNano()
	e, ok := cache[path]
	ts, hasTS := stamps[path]
	if checkFamily {
		if !st.IsReg {
			return
		}
		family := e.PiFamily
		stampOK := ok && e.MTime == mtime && e.Size == st.Size &&
			((hasTS && ts.settled && ts.stamp == st) || (!hasTS && st.SettledAt(readStart)))
		if family == "" || !stampOK {
			family = "pi"
			if _, hasTitle := OMPHeader(path); hasTitle {
				family = "omp"
			}
		}
		if family != h.Format {
			return
		}
	}

	var updatesSt, usageSt axdir.FileStamp
	var updatesMTime, updatesSize, usageMTime, usageSize int64
	if h.Format == "grok" {
		dir := filepath.Dir(path)
		if ust, err := axdir.StatPath(filepath.Join(dir, "updates.jsonl")); err == nil {
			updatesSt = ust
			updatesMTime = ust.MTimeNano()
			updatesSize = ust.Size
		}
		if ust, err := axdir.StatPath(filepath.Join(dir, "usage.json")); err == nil {
			usageSt = ust
			usageMTime = ust.MTimeNano()
			usageSize = ust.Size
		}
	}

	dst.path = path
	dst.mtime = mtime
	dst.size = st.Size

	basicMatch := ok &&
		e.UpdatesMTime == updatesMTime && e.UpdatesSize == updatesSize &&
		e.UsageMTime == usageMTime && e.UsageSize == usageSize &&
		e.MTime == mtime && e.Size == st.Size &&
		e.Format == h.Format && e.IDRe == h.IDRe

	stampMatch := false
	if basicMatch {
		if hasTS {
			stampMatch = ts.settled && ts.stamp == st && ts.updatesStamp == updatesSt && ts.usageStamp == usageSt
		} else {
			stampMatch = st.SettledAt(readStart) &&
				(!updatesSt.Valid || updatesSt.SettledAt(readStart)) &&
				(!usageSt.Valid || usageSt.SettledAt(readStart))
		}
	}

	if stampMatch {
		dst.sess = e.Sess
		dst.hasSess = true
		dst.cached = true
		if !hasTS {
			dst.newStamp = &transcriptStamp{
				stamp:        st,
				updatesStamp: updatesSt,
				usageStamp:   usageSt,
				settled:      true,
			}
		}
	} else {
		var prev *cacheEntry
		if ok && e.Format == h.Format && e.IDRe == h.IDRe && st.Size > e.Size && e.ByteOffset > 0 && e.ByteOffset <= st.Size && e.HeadHash != 0 {
			prevCopy := e
			prev = &prevCopy
		}
		res := parseByFormatWithState(h.Format, path, prev)
		if res.sess == nil {
			return
		}
		dst.sess = *res.sess
		dst.hasSess = true
		settled := st.SettledAt(readStart) &&
			(!updatesSt.Valid || updatesSt.SettledAt(readStart)) &&
			(!usageSt.Valid || usageSt.SettledAt(readStart))
		dst.miss = &scannedMiss{
			updatesMTime: updatesMTime,
			updatesSize:  updatesSize,
			usageMTime:   usageMTime,
			usageSize:    usageSize,
			byteOffset:   res.byteOffset,
			headHash:     res.headHash,
			hasActivity:  res.hasActivity,
			unknownCost:  res.unknownCost,
			lastMsgID:    res.lastMsgID,
			lastMsgTok:   res.lastMsgTok,
		}
		dst.newStamp = &transcriptStamp{
			stamp:        st,
			updatesStamp: updatesSt,
			usageStamp:   usageSt,
			settled:      settled,
		}
	}

	dst.sess.TranscriptAt = st.MTime()
	if updatesMTime > 0 && dst.sess.Last.IsZero() {
		// Grok's summary is the index, not the conversation stream.
		dst.sess.TranscriptAt = time.Unix(0, updatesMTime)
	}
}

func readTranscript(h config.Harness, path string, cache map[string]cacheEntry) transcriptFile {
	info, err := os.Stat(path)
	if err != nil || info.IsDir() {
		return transcriptFile{}
	}
	file := transcriptFile{path: path, info: info}
	if h.Format == "grok" {
		if updates, err := os.Stat(filepath.Join(filepath.Dir(path), "updates.jsonl")); err == nil {
			file.updatesMTime = updates.ModTime().UnixNano()
			file.updatesSize = updates.Size()
		}
		if usage, err := os.Stat(filepath.Join(filepath.Dir(path), "usage.json")); err == nil {
			file.usageMTime = usage.ModTime().UnixNano()
			file.usageSize = usage.Size()
		}
	}
	if e, ok := cache[path]; ok && e.UpdatesMTime == file.updatesMTime && e.UpdatesSize == file.updatesSize && e.UsageMTime == file.usageMTime && e.UsageSize == file.usageSize && e.MTime == info.ModTime().UnixNano() && e.Size == info.Size() && e.Format == h.Format && e.IDRe == h.IDRe {
		sess := e.Sess
		file.sess, file.cached = &sess, true
		file.byteOffset, file.headHash = e.ByteOffset, e.HeadHash
		file.hasActivity, file.unknownCost = e.HasActivity, e.UnknownCost
		file.lastMsgID, file.lastMsgTok = e.LastMsgID, e.LastMsgTok
	} else {
		var prev *cacheEntry
		if ok && e.Format == h.Format && e.IDRe == h.IDRe && info.Size() > e.Size && e.ByteOffset > 0 && e.ByteOffset <= info.Size() && e.HeadHash != 0 {
			prevCopy := e
			prev = &prevCopy
		}
		res := parseByFormatWithState(h.Format, path, prev)
		file.sess = res.sess
		file.byteOffset, file.headHash = res.byteOffset, res.headHash
		file.hasActivity, file.unknownCost = res.hasActivity, res.unknownCost
		file.lastMsgID, file.lastMsgTok = res.lastMsgID, res.lastMsgTok
	}
	if file.sess != nil {
		file.sess.TranscriptAt = info.ModTime()
		if file.updatesMTime > 0 && file.sess.Last.IsZero() {
			// Grok's summary is the index, not the conversation stream.
			file.sess.TranscriptAt = time.Unix(0, file.updatesMTime)
		}
	}
	return file
}
