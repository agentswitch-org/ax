package session

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"hash/fnv"
	"io"
	"os"
	"slices"

	"github.com/agentswitch-org/ax/internal/axlog"
)

type recordDecoder[T any] struct {
	reader    *bufio.Reader
	readErr   error
	retryLast bool
	Err       error
	Cursor    int
	Bytes     int64
	Record    T
}

func newRecordDecoder[T any](r io.Reader) *recordDecoder[T] {
	return &recordDecoder[T]{reader: bufio.NewReaderSize(r, 64*1024)}
}

func (d *recordDecoder[T]) Next() bool {
	if d.Err != nil {
		return false
	}
	for d.readErr == nil {
		line, err := d.reader.ReadSlice('\n')
		if err == bufio.ErrBufferFull {
			var fragments [][]byte
			for err == bufio.ErrBufferFull {
				fragments = append(fragments, bytes.Clone(line))
				line, err = d.reader.ReadSlice('\n')
			}
			line = slices.Concat(append(fragments, line)...)
		}
		d.readErr = err
		if len(line) == 0 {
			break
		}
		var record T
		err = json.Unmarshal(line, &record)
		if err != nil {
			var syntax *json.SyntaxError
			var value *json.UnmarshalTypeError
			if !errors.As(err, &syntax) && !errors.As(err, &value) {
				d.Err = err
				return false
			}
			d.Cursor++
			d.retryLast = syntax != nil && errors.Is(d.readErr, io.EOF)
			if !d.retryLast {
				d.Bytes += int64(len(line))
			}
			continue
		}
		d.Bytes += int64(len(line))
		d.Cursor++
		d.Record = record
		return true
	}
	d.Err = d.readErr
	return false
}

func (d *recordDecoder[T]) resumeCursor() int {
	if d.retryLast {
		return d.Cursor - 1
	}
	return d.Cursor
}

func hashHeadBytes(f *os.File) uint64 {
	var buf [256]byte
	n, _ := f.ReadAt(buf[:], 0)
	if n == 0 {
		return 0
	}
	h := fnv.New64a()
	_, _ = h.Write(buf[:n])
	return h.Sum64()
}

func parseRecords[T any](path string, consume func(*Session, *T)) *Session {
	s, _, _ := parseRecordsWithState[T](path, 0, 0, func(bool) *Session { return &Session{File: path} }, consume)
	return s
}

func parseRecordsWithState[T any](path string, offset int64, expectedHead uint64, init func(resumed bool) *Session, consume func(*Session, *T)) (*Session, int64, uint64) {
	f, err := os.Open(path)
	if err != nil {
		return nil, 0, 0
	}
	defer f.Close()
	head := hashHeadBytes(f)
	resumed := false
	if offset > 0 && expectedHead != 0 && head == expectedHead {
		if _, err := f.Seek(offset, io.SeekStart); err == nil {
			resumed = true
		} else {
			offset = 0
		}
	} else {
		offset = 0
	}
	s := init(resumed)
	dec := newRecordDecoder[T](f)
	dec.Bytes = offset
	for dec.Next() {
		consume(s, &dec.Record)
	}
	if dec.Err != nil && !errors.Is(dec.Err, io.EOF) {
		axlog.Printf("parse transcript %s: %v", path, dec.Err)
		return nil, 0, 0
	}
	return s, dec.Bytes, head
}
