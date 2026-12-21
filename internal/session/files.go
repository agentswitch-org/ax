package session

import (
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"sync"
	"sync/atomic"
	"time"

	"github.com/agentswitch-org/ax/internal/axdir"
	"github.com/agentswitch-org/ax/internal/config"
)

type transcriptFile struct {
	path         string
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

func transcriptFiles(h config.Harness, store config.Store, re *regexp.Regexp, idIdx int, cache map[string]cacheEntry) []transcriptFile {
	paths, _ := filepath.Glob(store.Glob)
	files := make([]transcriptFile, len(paths))
	var next atomic.Int64
	var workers sync.WaitGroup
	for range min(4, runtime.GOMAXPROCS(0), len(paths)) {
		workers.Go(func() {
			for i := int(next.Add(1) - 1); i < len(paths); i = int(next.Add(1) - 1) {
				path := paths[i]
				// Both CLIs honor PI_CODING_AGENT_DIR. Only omp writes a
				// padded title before the Session header in this shared store.
				if store.Source == "env:PI_CODING_AGENT_DIR" {
					e, cached := cache[path]
					omp := e.Format == "omp"
					if info, err := os.Stat(path); err != nil || !info.Mode().IsRegular() {
						continue
					} else if !cached || e.MTime != info.ModTime().UnixNano() || e.Size != info.Size() {
						_, omp = OMPHeader(path)
					}
					if omp != (h.Format == "omp") {
						continue
					}
				}
				file := readTranscript(h, path, cache)
				if file.sess != nil && file.sess.ID == "" {
					m := re.FindStringSubmatch(filepath.ToSlash(path))
					if m == nil || idIdx < 0 || idIdx >= len(m) {
						continue
					}
					file.sess.ID = m[idIdx]
				}
				if file.sess != nil && axdir.ValidateSessionID(file.sess.ID) != nil {
					continue
				}
				files[i] = file
			}
		})
	}
	workers.Wait()
	return files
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
