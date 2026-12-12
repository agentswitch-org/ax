package session

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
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

func parseRecords[T any](path string, consume func(*Session, *T)) *Session {
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()
	s := &Session{File: path}
	dec := newRecordDecoder[T](f)
	for dec.Next() {
		consume(s, &dec.Record)
	}
	if dec.Err != nil && !errors.Is(dec.Err, io.EOF) {
		axlog.Printf("parse transcript %s: %v", path, dec.Err)
		return nil
	}
	return s
}
