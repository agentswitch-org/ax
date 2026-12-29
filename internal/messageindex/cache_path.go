package messageindex

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/agentswitch-org/ax/internal/config"
)

const schemaVersion = 1

func cacheDirs() (base, axRoot, idxDir string, err error) {
	base = strings.TrimSpace(os.Getenv("XDG_CACHE_HOME"))
	if base == "" {
		home, herr := os.UserHomeDir()
		if herr != nil || strings.TrimSpace(home) == "" {
			return "", "", "", errors.New("messageindex: cannot resolve user cache directory")
		}
		base = filepath.Join(home, ".cache")
	}
	base = filepath.Clean(base)
	axRoot = filepath.Join(base, "ax")
	idxDir = filepath.Join(axRoot, "messageindex")
	return base, axRoot, idxDir, nil
}

// InventoryKey binds both SQL caches and AXQL continuations to the configured sources.
func InventoryKey(cfg config.Config) string {
	h := sha256.New()
	writePart := func(s string) {
		_, _ = io.WriteString(h, s)
		_, _ = h.Write([]byte{0})
	}
	writePart(fmt.Sprintf("v%d", schemaVersion))
	cfgPath := config.Path()
	if abs, err := filepath.Abs(cfgPath); err == nil {
		cfgPath = abs
	}
	writePart(filepath.Clean(cfgPath))

	harnesses := slices.Clone(cfg.Harnesses)
	slices.SortFunc(harnesses, func(a, b config.Harness) int {
		if c := strings.Compare(a.Name, b.Name); c != 0 {
			return c
		}
		return strings.Compare(a.Format, b.Format)
	})
	for _, hr := range harnesses {
		writePart("H")
		writePart(hr.Name)
		writePart(hr.Format)
		for _, g := range hr.Glob {
			writePart("G:" + g)
		}
		for _, d := range hr.DB {
			writePart("D:" + d)
		}
		for _, st := range hr.Stores {
			writePart("S")
			writePart(st.Glob)
			writePart(st.DB)
			writePart(st.Label)
			writePart(st.Root)
			writePart(st.Xlate)
			if st.Primary {
				writePart("1")
			} else {
				writePart("0")
			}
		}
	}

	adapters := cfg.EnabledAdapters("harness")
	slices.SortFunc(adapters, func(a, b config.Adapter) int {
		return strings.Compare(a.Name, b.Name)
	})
	for _, a := range adapters {
		writePart("A")
		writePart(a.Name)
		for _, arg := range a.Exec {
			writePart("E:" + arg)
		}
		if len(a.Env) > 0 {
			keys := make([]string, 0, len(a.Env))
			for k := range a.Env {
				keys = append(keys, k)
			}
			slices.Sort(keys)
			for _, k := range keys {
				writePart("V:" + k + "=" + a.Env[k])
			}
		}
	}

	sum := h.Sum(nil)
	return hex.EncodeToString(sum[:8])
}

func resolveCacheDBPath(cfg config.Config, createDirs bool) (string, error) {
	base, axRoot, idxDir, err := cacheDirs()
	if err != nil {
		return "", err
	}
	if err := validateOrCreateCacheDirs(base, axRoot, idxDir, createDirs); err != nil {
		return "", err
	}
	name := fmt.Sprintf("index-v%d-%s.db", schemaVersion, InventoryKey(cfg))
	dbPath := filepath.Join(idxDir, name)
	mu := lifecycleMuStripes.forPath(dbPath)
	mu.Lock()
	defer mu.Unlock()
	if err := checkSafeDBFiles(dbPath); err != nil {
		return "", err
	}
	return dbPath, nil
}

func dbSidecarPaths(dbPath string) []string {
	return []string{
		dbPath,
		dbPath + "-wal",
		dbPath + "-shm",
		dbPath + "-journal",
		dbPath + ".lock",
	}
}
