package session

import (
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"sync"
	"sync/atomic"

	"github.com/agentswitch-org/ax/internal/axdir"
	"github.com/agentswitch-org/ax/internal/config"
)

type transcriptFile struct {
	path   string
	info   os.FileInfo
	cached bool
	sess   *Session
}

func transcriptFiles(h config.Harness, glob string, re *regexp.Regexp, idIdx int, cache map[string]cacheEntry) []transcriptFile {
	paths, _ := filepath.Glob(glob)
	files := make([]transcriptFile, len(paths))
	var next atomic.Int64
	var workers sync.WaitGroup
	for range min(4, runtime.GOMAXPROCS(0), len(paths)) {
		workers.Go(func() {
			for i := int(next.Add(1) - 1); i < len(paths); i = int(next.Add(1) - 1) {
				path := paths[i]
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
	if e, ok := cache[path]; ok && e.MTime == info.ModTime().UnixNano() && e.Size == info.Size() && e.Format == h.Format && e.IDRe == h.IDRe {
		file.sess, file.cached = &e.Sess, true
	} else {
		file.sess = ParseByFormat(h.Format, path)
	}
	return file
}
