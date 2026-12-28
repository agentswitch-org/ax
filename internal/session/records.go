package session

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"hash/fnv"
	"io"
	"os"
	"slices"
	"sync"

	"github.com/agentswitch-org/ax/internal/axlog"
)

// ErrMalformedRecord reports a corrupted or non-object JSONL record during
// strict history recovery. Tolerant preview decoders do not return this error.
var ErrMalformedRecord = errors.New("malformed transcript record")

// readJSONLLine reads one newline-delimited record of arbitrary length without
// losing trailing bytes or the final read error.
func readJSONLLine(r *bufio.Reader) ([]byte, error) {
	line, err := r.ReadSlice('\n')
	if err == bufio.ErrBufferFull {
		var fragments [][]byte
		for err == bufio.ErrBufferFull {
			fragments = append(fragments, bytes.Clone(line))
			line, err = r.ReadSlice('\n')
		}
		line = slices.Concat(append(fragments, line)...)
	}
	return line, err
}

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
		line, err := readJSONLLine(d.reader)
		d.readErr = err
		if len(line) == 0 {
			break
		}
		var record T
		if err = json.Unmarshal(line, &record); err != nil {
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

// strictRecordDecoder decodes JSONL records for history recovery. Unlike the
// tolerant preview recordDecoder, it fails on interior malformed records,
// non-object records, type mismatches, malformed tails, and any non-EOF I/O
// error, while distinguishing an append-pending partial JSON object at EOF.
type strictRecordDecoder[T any] struct {
	reader          *bufio.Reader
	readErr         error
	Err             error
	Bytes           int64
	RawBytes        int64
	PartialTail     bool
	EndsWithNewline bool
	Record          T
	committedHash   hash.Hash
	rawHash         hash.Hash
}

func newStrictRecordDecoder[T any](r io.Reader, committedHash, rawHash hash.Hash) *strictRecordDecoder[T] {
	return &strictRecordDecoder[T]{
		reader:          bufio.NewReaderSize(r, 64*1024),
		EndsWithNewline: true,
		committedHash:   committedHash,
		rawHash:         rawHash,
	}
}

func isPartialJSONObject(trimmed []byte, unmarshalErr error) bool {
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return false
	}
	var syntax *json.SyntaxError
	if !errors.As(unmarshalErr, &syntax) {
		return false
	}
	var probe struct{}
	return errors.Is(json.NewDecoder(bytes.NewReader(trimmed)).Decode(&probe), io.ErrUnexpectedEOF)
}

func (d *strictRecordDecoder[T]) failOrReadErr(fallback error) bool {
	if d.readErr != nil && !errors.Is(d.readErr, io.EOF) {
		d.Err = d.readErr
	} else {
		d.Err = fallback
	}
	return false
}

func (d *strictRecordDecoder[T]) commit(line []byte) {
	d.Bytes += int64(len(line))
	if d.committedHash != nil {
		_, _ = d.committedHash.Write(line)
	}
}

func (d *strictRecordDecoder[T]) Next() bool {
	if d.Err != nil {
		return false
	}
	for d.readErr == nil {
		line, err := readJSONLLine(d.reader)
		d.readErr = err
		if len(line) == 0 {
			break
		}
		d.RawBytes += int64(len(line))
		if d.rawHash != nil {
			_, _ = d.rawHash.Write(line)
		}
		terminated := line[len(line)-1] == '\n'
		trimmed := bytes.TrimSpace(line)
		if len(trimmed) == 0 {
			if d.readErr != nil && !errors.Is(d.readErr, io.EOF) {
				d.Err = d.readErr
				return false
			}
			if !terminated && errors.Is(d.readErr, io.EOF) {
				d.EndsWithNewline, d.Err = false, io.EOF
				return false
			}
			d.commit(line)
			continue
		}
		if trimmed[0] != '{' {
			return d.failOrReadErr(fmt.Errorf("%w: expected JSON object", ErrMalformedRecord))
		}
		var record T
		if uErr := json.Unmarshal(trimmed, &record); uErr != nil {
			if !terminated && errors.Is(d.readErr, io.EOF) && isPartialJSONObject(trimmed, uErr) {
				d.PartialTail, d.Err = true, io.EOF
				return false
			}
			return d.failOrReadErr(fmt.Errorf("%w: %v", ErrMalformedRecord, uErr))
		}
		d.commit(line)
		d.EndsWithNewline, d.Record = terminated, record
		return true
	}
	d.Err = d.readErr
	return false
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

var recordReaderPool = sync.Pool{
	New: func() any {
		return bufio.NewReaderSize(nil, 64*1024)
	},
}

func getRecordReader(r io.Reader) *bufio.Reader {
	br := recordReaderPool.Get().(*bufio.Reader)
	br.Reset(r)
	return br
}

func putRecordReader(br *bufio.Reader) {
	br.Reset(nil)
	recordReaderPool.Put(br)
}

func parseRecordsWithState[T any](path string, prev *cacheEntry, allowResume bool, onResume func(*Session), consume func(*Session, *T)) (*Session, int64, uint64) {
	f, err := os.Open(path)
	if err != nil {
		return nil, 0, 0
	}
	defer f.Close()
	head := hashHeadBytes(f)
	var offset int64
	var s *Session
	if allowResume && prev != nil && prev.ByteOffset > 0 && prev.HeadHash != 0 && head == prev.HeadHash {
		if _, err := f.Seek(prev.ByteOffset, io.SeekStart); err == nil {
			offset = prev.ByteOffset
			base := prev.Sess
			base.File = path
			s = &base
			if onResume != nil {
				onResume(s)
			}
		}
	}
	if s == nil {
		s = &Session{File: path}
	}
	br := getRecordReader(f)
	defer putRecordReader(br)
	dec := recordDecoder[T]{reader: br, Bytes: offset}
	for dec.Next() {
		consume(s, &dec.Record)
	}
	if dec.Err != nil && !errors.Is(dec.Err, io.EOF) {
		axlog.Printf("parse transcript %s: %v", path, dec.Err)
		return nil, 0, 0
	}
	return s, dec.Bytes, head
}
