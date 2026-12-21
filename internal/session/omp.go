package session

import (
	"encoding/json"
	"io"
	"os"
)

// OMP writes a fixed-width, mutable title before the v3 Session header.
// The filename is not authoritative (imports and child Sessions can be renamed).
func OMPHeader(path string) (id string, hasTitle bool) {
	f, err := os.Open(path)
	if err != nil {
		return "", false
	}
	defer f.Close()
	dec := json.NewDecoder(io.LimitReader(f, 1<<20))
	var header struct{ Type, ID string }
	if dec.Decode(&header) != nil {
		return "", false
	}
	if header.Type == "title" {
		hasTitle = true
		header.ID = ""
		if dec.Decode(&header) != nil {
			return "", true
		}
	}
	if header.Type != "session" {
		return "", hasTitle
	}
	return header.ID, hasTitle
}
