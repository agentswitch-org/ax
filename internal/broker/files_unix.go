//go:build darwin || linux

package broker

import (
	"bytes"
	"unicode/utf8"
)

// iTerm treats even an empty inline image capability probe as a request
// to display a file. Withhold just the possible introducer, then discard
// the payload incrementally. Other OSC 1337 records (e.g. CurrentDir),
// keyboard queries and adjacent text pass through unchanged.
type fileFilter struct {
	prefix        []byte
	drop          bool
	continuations int
}

func (f *fileFilter) filter(data []byte) []byte {
	if len(f.prefix) != 0 {
		data = append(f.prefix, data...)
		f.prefix = nil
	}
	start, n := 0, 0
	for i, b := range data {
		if f.continuations > 0 && !utf8.RuneStart(b) {
			f.continuations--
			continue
		}
		f.continuations = 0
		if b >= 0xc2 && b <= 0xf4 {
			f.continuations = 1
			if b >= 0xe0 {
				f.continuations++
			}
			if b >= 0xf0 {
				f.continuations++
			}
		}
		if f.drop {
			switch b {
			case '\a', 0x9c, 0x18, 0x1a:
				f.drop, start = false, i+1
				continue
			case 0x1b:
				if i+1 == len(data) {
					// Keep the ESC itself until we know if this is ST or
					// the start of a different sequence. Never overwrite
					// the next chunk's first byte to put it back.
					f.prefix = []byte{0x1b}
					return data[:n]
				}
				f.drop, start = false, i
				if data[i+1] == '\\' {
					start = i + 2
					continue
				}
			default:
				continue
			}
		}
		if b != 0x1b && b != 0x9d {
			continue
		}
		rest := data[i+1:]
		if b == 0x1b && len(rest) != 0 {
			if rest[0] != ']' {
				continue
			}
			rest = rest[1:]
		}
		for _, name := range []string{"1337;File", "1337;MultipartFile"} {
			if !bytes.HasPrefix([]byte(name), rest) && !bytes.HasPrefix(rest, []byte(name)) {
				continue
			}
			n += copy(data[n:], data[start:i])
			if len(rest) < len(name) {
				f.prefix = bytes.Clone(data[i:])
				return data[:n]
			}
			f.drop = true
			break
		}
	}
	if !f.drop {
		n += copy(data[n:], data[start:])
	}
	return data[:n]
}
