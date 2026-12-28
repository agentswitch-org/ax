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

type scannedMiss struct {
	piFamily    string
	stamp       axdir.FileStamp
	updates     axdir.FileStamp
	usage       axdir.FileStamp
	settled     bool
	byteOffset  int64
	headHash    uint64
	hasActivity bool
	unknownCost bool
	lastMsgID   string
	lastMsgTok  NormTokens
}

type scannedTranscript struct {
	path    string
	sess    Session
	miss    *scannedMiss
	hasSess bool
}

func (f *scannedTranscript) cacheEntry(h config.Harness) cacheEntry {
	m := f.miss
	s := f.sess
	s.Title = clipIndexedTitle(s.Title)
	return cacheEntry{
		Stamp: m.stamp, Updates: m.updates, Usage: m.usage, Settled: m.settled,
		ByteOffset: m.byteOffset, HeadHash: m.headHash,
		HasActivity: m.hasActivity, UnknownCost: m.unknownCost,
		LastMsgID: m.lastMsgID, LastMsgTok: m.lastMsgTok,
		Format: h.Format, IDRe: h.IDRe, Sess: s, PiFamily: m.piFamily,
	}
}

func scanTranscriptFiles(h config.Harness, store config.Store, re *regexp.Regexp, idIdx int, cache map[string]cacheEntry, readStart time.Time) []scannedTranscript {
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
		scanTranscriptInto(h, path, checkFamily, cache, readStart, dst)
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

func scanTranscriptInto(h config.Harness, path string, checkFamily bool, cache map[string]cacheEntry, readStart time.Time, dst *scannedTranscript) {
	st, err := axdir.StatPath(path)
	if err != nil || !st.IsReg {
		return
	}
	e, ok := cache[path]
	stampOK := ok && e.Settled && e.Stamp == st
	if checkFamily {
		family := e.PiFamily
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

	var updates, usage axdir.FileStamp
	sidecarsOK := true
	if h.Format == "grok" {
		dir := filepath.Dir(path)
		updates, err = axdir.StatPath(filepath.Join(dir, "updates.jsonl"))
		sidecarsOK = err == nil || os.IsNotExist(err)
		usage, err = axdir.StatPath(filepath.Join(dir, "usage.json"))
		sidecarsOK = sidecarsOK && (err == nil || os.IsNotExist(err))
	}

	dst.path = path
	sameReader := ok && e.Format == h.Format && e.IDRe == h.IDRe
	if sameReader && stampOK && sidecarsOK && e.Updates == updates && e.Usage == usage {
		dst.sess = e.Sess
	} else {
		var prev *cacheEntry
		if sameReader && st.Dev == e.Stamp.Dev && st.Ino == e.Stamp.Ino && st.Size > e.Stamp.Size && e.ByteOffset > 0 && e.ByteOffset <= st.Size && e.HeadHash != 0 {
			prevCopy := e
			prev = &prevCopy
		}
		res := parseByFormatWithState(h.Format, path, prev)
		if res.sess == nil {
			return
		}
		dst.sess = *res.sess
		dst.miss = &scannedMiss{
			stamp:   st,
			updates: updates,
			usage:   usage,
			settled: sidecarsOK && st.SettledAt(readStart) &&
				(!updates.Valid || updates.SettledAt(readStart)) &&
				(!usage.Valid || usage.SettledAt(readStart)),
			byteOffset:  res.byteOffset,
			headHash:    res.headHash,
			hasActivity: res.hasActivity,
			unknownCost: res.unknownCost,
			lastMsgID:   res.lastMsgID,
			lastMsgTok:  res.lastMsgTok,
		}
	}

	dst.hasSess = true
	dst.sess.TranscriptAt = st.MTime()
	if updates.Valid && dst.sess.Last.IsZero() {
		// Grok's summary is the index, not the conversation stream.
		dst.sess.TranscriptAt = updates.MTime()
	}
}
