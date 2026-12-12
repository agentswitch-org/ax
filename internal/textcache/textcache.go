package textcache

import (
	"crypto/sha1"
	"encoding/hex"
	"os"
	"path/filepath"

	"github.com/agentswitch-org/ax/internal/axdir"
	"github.com/agentswitch-org/ax/internal/session"
)

func dir() string {
	return axdir.StatePath("text")
}

func pathFor(format, transcript string) string {
	version := "v3"
	if format == "antigravity" {
		version = "v4" // discard cached CLI metadata surrounding user requests
	}
	sum := sha1.Sum([]byte(version + "\x00" + format + "\x00" + transcript))
	return filepath.Join(dir(), hex.EncodeToString(sum[:])+".txt")
}

func Ensure(format, transcript string) string {
	cache := pathFor(format, transcript)
	src, err := os.Stat(transcript)
	if err != nil {
		return ""
	}
	if dst, err := os.Stat(cache); err == nil && !src.ModTime().After(dst.ModTime()) {
		return cache
	}
	if err := os.MkdirAll(dir(), 0o700); err != nil {
		return ""
	}
	if err := axdir.WriteFileAtomic(cache, []byte(session.FullText(format, transcript)), 0o600); err != nil {
		return ""
	}
	return cache
}
