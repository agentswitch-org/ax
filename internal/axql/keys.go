package axql

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
)

// SessionReference qualifies a host-local Session ID for SQL joins. Missing
// parent and sender references must stay empty so callers emit NULL.
func SessionReference(host, id string) string {
	if host == "" || id == "" {
		return id
	}
	return host + "/" + id
}

// OpaqueLocationKey returns the deterministic, opaque Location key used in
// AXQL locations rows, sessions.location_id, session_locations.location_id,
// and picker-local panes.location_id. It never exposes raw multiplexer socket
// paths or NUL separators.
func OpaqueLocationKey(host, rawLocationKey string) string {
	if rawLocationKey == "" {
		return ""
	}
	h := sha256.New()
	h.Write([]byte("ax-axql-loc-v1\x00"))
	h.Write([]byte(host))
	h.Write([]byte{0})
	h.Write([]byte(rawLocationKey))
	sum := h.Sum(nil)
	return "loc:" + hex.EncodeToString(sum[:16])
}

// OpaqueLocationInstance returns an opaque deterministic Location instance
// identifier so locations.instance never leaks local multiplexer socket paths,
// filesystem paths, or control characters.
func OpaqueLocationInstance(host, rawInstance string) string {
	if rawInstance == "" {
		return ""
	}
	h := sha256.New()
	h.Write([]byte("ax-axql-inst-v1\x00"))
	h.Write([]byte(host))
	h.Write([]byte{0})
	h.Write([]byte(rawInstance))
	sum := h.Sum(nil)
	return "inst:" + hex.EncodeToString(sum[:12])
}

// OpaqueSessionLocationKey returns the deterministic, opaque key for a single
// verified live session-to-location attachment row in session_locations.
func OpaqueSessionLocationKey(sessionKey, opaqueLocationKey string) string {
	if sessionKey == "" || opaqueLocationKey == "" {
		return ""
	}
	h := sha256.New()
	h.Write([]byte("ax-axql-sloc-v1\x00"))
	writeLenPrefixed(h, sessionKey)
	writeLenPrefixed(h, opaqueLocationKey)
	sum := h.Sum(nil)
	return "sloc:" + hex.EncodeToString(sum[:16])
}

// OpaqueHostKey returns a deterministic, non-routable opaque host row key.
func OpaqueHostKey(parts ...string) string {
	h := sha256.New()
	for _, part := range parts {
		writeLenPrefixed(h, part)
	}
	sum := h.Sum(nil)
	return "host:" + hex.EncodeToString(sum[:16])
}

func writeLenPrefixed(h interface{ Write([]byte) (int, error) }, s string) {
	var buf [8]byte
	binary.BigEndian.PutUint64(buf[:], uint64(len(s)))
	_, _ = h.Write(buf[:])
	_, _ = h.Write([]byte(s))
}
