package convert

import (
	"bufio"
	"io"
)

type multilineJSONReader struct {
	reader          *bufio.Reader
	quoted, escaped bool
	pending         byte
	Newlines        int
}

func newMultilineJSONReader(r io.Reader) *multilineJSONReader {
	return &multilineJSONReader{reader: bufio.NewReader(r)}
}

func (r *multilineJSONReader) Read(p []byte) (int, error) {
	for i := range p {
		if r.pending != 0 {
			p[i], r.pending = r.pending, 0
			continue
		}
		b, err := r.reader.ReadByte()
		if err != nil {
			return i, err
		}
		if r.quoted && !r.escaped && (b == '\n' || b == '\r') {
			p[i], r.pending = '\\', 'n'
			if b == '\r' {
				r.pending = 'r'
			}
			r.Newlines++
			continue
		}
		p[i] = b
		if r.escaped {
			r.escaped = false
		} else if b == '\\' && r.quoted {
			r.escaped = true
		} else if b == '"' {
			r.quoted = !r.quoted
		}
	}
	return len(p), nil
}
