package backup

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/config"
)

func makeTestRecord(id, harnessName, dir, title string, last time.Time, mediaBytes int) SessionRecord {
	rec := SessionRecord{
		SchemaVersion: SchemaVersion,
		Origin: SessionOrigin{
			NodeID:    "node-srv01",
			Hostname:  "srv-01",
			OS:        "linux",
			Harness:   harnessName,
			Format:    harnessName,
			SessionID: id,
			Dir:       dir,
		},
		Created: last.Add(-time.Minute),
		Messages: []Message{
			{
				Role:  "user",
				Time:  last.Add(-time.Minute),
				Parts: []Part{{Kind: "text", Text: "hello " + title}},
			},
			{
				Role:  "assistant",
				Model: "test-model",
				Time:  last,
				Parts: []Part{{Kind: "text", Text: "reply " + title}},
			},
		},
	}
	rec.Summary.ID = id
	rec.Summary.Harness = harnessName
	rec.Summary.Dir = dir
	rec.Summary.Title = title
	rec.Summary.Model = "test-model"
	rec.Summary.Last = last
	if mediaBytes > 0 {
		blob := bytes.Repeat([]byte("A"), mediaBytes)
		rec.Messages[0].Parts = append(rec.Messages[0].Parts, Part{
			Kind: "image",
			MIME: "image/png",
			Data: base64.StdEncoding.EncodeToString(blob),
		})
	}
	return rec
}

func TestArchiveWriteInspectVerifyAndMediaLimit(t *testing.T) {
	now := time.Date(2026, 12, 21, 14, 30, 0, 0, time.UTC)
	rec := makeTestRecord("sess-media-1", "claude", "/work/app", "big image", now, 2048)
	ApplyMediaLimit(&rec, 1024)
	if len(rec.OmittedMedia) != 1 || rec.OmittedMedia[0].DecodedBytes != 2048 {
		t.Fatalf("expected oversized inline media omitted, got %+v", rec.OmittedMedia)
	}

	var buf bytes.Buffer
	m := Manifest{
		BackupID:  "abc123",
		Kind:      KindFull,
		CreatedAt: now,
		NodeID:    "node-srv01",
		Hostname:  "srv-01",
		OS:        "linux",
	}
	writtenManifest, err := WriteArchive(&buf, m, []SessionRecord{rec})
	if err != nil {
		t.Fatalf("WriteArchive: %v", err)
	}
	if writtenManifest.SessionCount != 1 || writtenManifest.Sessions[0].OmittedMedia != 1 {
		t.Fatalf("unexpected written manifest: %+v", writtenManifest)
	}

	ar, err := OpenArchive(bytes.NewReader(buf.Bytes()), int64(buf.Len()))
	if err != nil {
		t.Fatalf("OpenArchive: %v", err)
	}
	vr := ar.Verify()
	if !vr.OK || vr.Verified != 1 {
		t.Fatalf("Verify failed: %+v", vr)
	}

	// Corrupt expected checksum and verify ReadSession rejects tampered data.
	row := writtenManifest.Sessions[0]
	row.SHA256 = strings.Repeat("0", 64)
	if _, err := ar.ReadSession(row); err == nil {
		t.Fatal("expected checksum mismatch error")
	}
}

func TestS3StoreSigV4RangeReadsAndList(t *testing.T) {
	var mu sync.Mutex
	objects := map[string][]byte{}
	var rangeReads atomic.Int64
	var fullGets atomic.Int64
	var sawSigV4 atomic.Bool

	var transferred atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.Header.Get("Authorization"), "AWS4-HMAC-SHA256 ") &&
			r.Header.Get("X-Amz-Content-Sha256") != "" &&
			r.Header.Get("X-Amz-Date") != "" {
			sawSigV4.Store(true)
		}
		trimmed := strings.TrimPrefix(r.URL.Path, "/")
		_, key, _ := strings.Cut(trimmed, "/")

		// ListObjectsV2
		if r.Method == http.MethodGet && r.URL.Query().Get("list-type") == "2" {
			prefix := r.URL.Query().Get("prefix")
			type content struct {
				Key          string    `xml:"Key"`
				Size         int64     `xml:"Size"`
				LastModified time.Time `xml:"LastModified"`
			}
			type respXML struct {
				XMLName     xml.Name  `xml:"ListBucketResult"`
				IsTruncated bool      `xml:"IsTruncated"`
				Contents    []content `xml:"Contents"`
			}
			mu.Lock()
			var list []content
			for k, data := range objects {
				if strings.HasPrefix(k, prefix) {
					list = append(list, content{Key: k, Size: int64(len(data)), LastModified: time.Now().UTC()})
				}
			}
			mu.Unlock()
			w.Header().Set("Content-Type", "application/xml")
			_ = xml.NewEncoder(w).Encode(respXML{Contents: list})
			return
		}

		switch r.Method {
		case http.MethodPut:
			body, _ := io.ReadAll(r.Body)
			mu.Lock()
			objects[key] = body
			mu.Unlock()
			w.WriteHeader(http.StatusOK)
		case http.MethodHead:
			mu.Lock()
			data, ok := objects[key]
			mu.Unlock()
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			w.Header().Set("Content-Length", strconv.Itoa(len(data)))
			w.Header().Set("Last-Modified", time.Now().UTC().Format(http.TimeFormat))
			w.WriteHeader(http.StatusOK)
		case http.MethodGet:
			mu.Lock()
			data, ok := objects[key]
			mu.Unlock()
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			rng := r.Header.Get("Range")
			if strings.HasPrefix(rng, "bytes=") {
				rangeReads.Add(1)
				parts := strings.Split(strings.TrimPrefix(rng, "bytes="), "-")
				start, _ := strconv.ParseInt(parts[0], 10, 64)
				end, _ := strconv.ParseInt(parts[1], 10, 64)
				if end >= int64(len(data)) {
					end = int64(len(data)) - 1
				}
				chunk := data[start : end+1]
				transferred.Add(int64(len(chunk)))
				w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, len(data)))
				w.Header().Set("Content-Length", strconv.Itoa(len(chunk)))
				w.WriteHeader(http.StatusPartialContent)
				_, _ = w.Write(chunk)
				return
			}
			fullGets.Add(1)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(data)
		}
	}))
	defer srv.Close()

	t.Setenv("AWS_ACCESS_KEY_ID", "AKIAEXAMPLE")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "secret-example-key")
	t.Setenv("AWS_REGION", "us-east-1")

	cfg := config.Config{
		Backups: []config.BackupLocation{{
			Name:      "test-s3",
			URI:       "s3://ax-test-bucket/bak",
			Region:    "us-east-1",
			Endpoint:  srv.URL,
			PathStyle: true,
		}},
	}
	st, err := OpenStore(cfg, "test-s3")
	if err != nil {
		t.Fatalf("OpenStore s3: %v", err)
	}

	// Build a multi-session archive (with large padding so we prove range read doesn't fetch everything).
	now := time.Date(2026, 12, 21, 15, 0, 0, 0, time.UTC)
	var recs []SessionRecord
	for i := range 5 {
		r := makeTestRecord("s3-sess-"+strconv.Itoa(i), "claude", "/repo", "session "+strconv.Itoa(i), now.Add(time.Duration(i)*time.Second), 0)
		var text strings.Builder
		for j := range 6000 {
			fmt.Fprintf(&text, "%x", sha256.Sum256([]byte(fmt.Sprintf("%d/%d", i, j))))
		}
		r.Messages[1].Parts[0].Text = text.String()
		recs = append(recs, r)
	}
	var archiveBuf bytes.Buffer
	if _, err := WriteArchive(&archiveBuf, Manifest{
		BackupID:  "s3test01",
		CreatedAt: now,
		NodeID:    "node-srv01",
		Hostname:  "srv-01",
	}, recs); err != nil {
		t.Fatalf("WriteArchive: %v", err)
	}

	ctx := context.Background()
	fname := FormatFilename(now, "srv-01", "s3test01")
	if _, err := st.Put(ctx, fname, bytes.NewReader(archiveBuf.Bytes())); err != nil {
		t.Fatalf("s3 Put: %v", err)
	}
	if !sawSigV4.Load() {
		t.Fatal("expected AWS SigV4 Authorization header on S3 requests")
	}

	objs, err := st.List(ctx)
	if err != nil || len(objs) != 1 || objs[0].Name != fname {
		t.Fatalf("s3 List failed: objs=%+v err=%v", objs, err)
	}

	// Inspect manifest via remote HTTP Range reads (zero full GETs).
	manifest, _, err := Inspect(ctx, cfg, fname, "test-s3", FilterOptions{Query: "session 3"}, nil)
	if err != nil {
		t.Fatalf("Inspect s3: %v", err)
	}
	if len(manifest.Sessions) != 1 || manifest.Sessions[0].SessionID != "s3-sess-3" {
		t.Fatalf("unexpected s3 filtered manifest: %+v", manifest.Sessions)
	}
	if fullGets.Load() != 0 || rangeReads.Load() == 0 {
		t.Fatalf("expected HTTP Range reads only (range=%d full=%d)", rangeReads.Load(), fullGets.Load())
	}

	// Fetch just 1 session record selectively.
	gotRec, _, err := ReadSessionRecord(ctx, cfg, fname, "test-s3", "s3-sess-3", nil)
	if err != nil || gotRec.Origin.SessionID != "s3-sess-3" {
		t.Fatalf("ReadSessionRecord s3 failed: rec=%+v err=%v", gotRec.Origin, err)
	}
	if total := transferred.Load(); total <= 0 || total >= int64(archiveBuf.Len()/2) {
		t.Fatalf("manifest + selective Session read transferred %d of %d bytes", total, archiveBuf.Len())
	}
}

func TestSFTPStoreWireProtocolAndRangeReads(t *testing.T) {
	root := t.TempDir()
	st := newSFTPStoreWithDialer("sftp://vault/backups", root, func(ctx context.Context) (sftpTransport, error) {
		return startInProcessSFTPServer(root), nil
	})

	now := time.Date(2026, 12, 21, 16, 0, 0, 0, time.UTC)
	rec := makeTestRecord("sftp-sess-1", "omp", "/src/app", "vault vol test", now, 0)
	var archiveBuf bytes.Buffer
	if _, err := WriteArchive(&archiveBuf, Manifest{
		BackupID:  "sftptest1",
		CreatedAt: now,
		NodeID:    "node-lap",
		Hostname:  "laptop1",
	}, []SessionRecord{rec}); err != nil {
		t.Fatalf("WriteArchive: %v", err)
	}

	ctx := context.Background()
	fname := FormatFilename(now, "laptop1", "sftptest1")
	if _, err := st.Put(ctx, fname, bytes.NewReader(archiveBuf.Bytes())); err != nil {
		t.Fatalf("sftp Put: %v", err)
	}

	objs, err := st.List(ctx)
	if err != nil || len(objs) != 1 || objs[0].Name != fname {
		t.Fatalf("sftp List failed: objs=%+v err=%v", objs, err)
	}

	ra, size, err := st.OpenReaderAt(ctx, fname)
	if err != nil {
		t.Fatalf("sftp OpenReaderAt: %v", err)
	}
	defer ra.Close()

	ar, err := OpenArchive(ra, size)
	if err != nil {
		t.Fatalf("OpenArchive over SFTP: %v", err)
	}
	vr := ar.Verify()
	if !vr.OK || vr.Verified != 1 || vr.BackupID != "sftptest1" {
		t.Fatalf("SFTP archive verify failed: %+v", vr)
	}
}

func TestInspectMergedAndStdioRoundTrip(t *testing.T) {
	dir := t.TempDir()
	cfg := config.Config{
		Backups: []config.BackupLocation{{Name: "local", URI: dir}},
	}
	st, err := OpenStore(cfg, "local")
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	t1 := time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC)
	t2 := time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC)

	var b1, b2 bytes.Buffer
	_, _ = WriteArchive(&b1, Manifest{BackupID: "old1", CreatedAt: t1, NodeID: "s01", Hostname: "srv-01"}, []SessionRecord{
		makeTestRecord("shared-1", "claude", "/repo", "old title", t1, 0),
		makeTestRecord("only-old", "codex", "/repo", "only old", t1, 0),
	})
	_, _ = WriteArchive(&b2, Manifest{BackupID: "new2", CreatedAt: t2, NodeID: "s01", Hostname: "srv-01"}, []SessionRecord{
		makeTestRecord("shared-1", "claude", "/repo", "new title", t2, 0),
	})
	_, _ = st.Put(ctx, FormatFilename(t1, "srv-01", "old1"), bytes.NewReader(b1.Bytes()))
	_, _ = st.Put(ctx, FormatFilename(t2, "srv-01", "new2"), bytes.NewReader(b2.Bytes()))

	merged, _, err := InspectMerged(ctx, cfg, "local", FilterOptions{})
	if err != nil {
		t.Fatalf("InspectMerged: %v", err)
	}
	if len(merged) != 2 {
		t.Fatalf("expected 2 merged sessions, got %d: %+v", len(merged), merged)
	}
	if merged[0].Summary.SessionID != "shared-1" || merged[0].Summary.Title != "new title" || merged[0].BackupID != "new2" {
		t.Fatalf("expected newest revision of shared-1 first, got %+v", merged[0])
	}

	// Verify stdin "-" inspect + verify.
	m, _, err := Inspect(ctx, cfg, "-", "", FilterOptions{}, bytes.NewReader(b2.Bytes()))
	if err != nil || m.BackupID != "new2" || len(m.Sessions) != 1 {
		t.Fatalf("stdin inspect failed: m=%+v err=%v", m, err)
	}
	vr, _, err := Verify(ctx, cfg, "-", "", bytes.NewReader(b2.Bytes()))
	if err != nil || !vr.OK || vr.Verified != 1 {
		t.Fatalf("stdin verify failed: vr=%+v err=%v", vr, err)
	}
}

// --- In-process SFTP v3 server for portable unit testing ---

type pipeTransport struct {
	r *io.PipeReader
	w *io.PipeWriter
}

func (p *pipeTransport) Read(b []byte) (int, error)  { return p.r.Read(b) }
func (p *pipeTransport) Write(b []byte) (int, error) { return p.w.Write(b) }
func (p *pipeTransport) Close() error {
	_ = p.w.Close()
	return p.r.Close()
}

func startInProcessSFTPServer(root string) sftpTransport {
	c2sR, c2sW := io.Pipe()
	s2cR, s2cW := io.Pipe()
	go serveSFTPv3(root, c2sR, s2cW)
	return &pipeTransport{r: s2cR, w: c2sW}
}

func serveSFTPv3(root string, r io.Reader, w io.WriteCloser) {
	defer w.Close()
	files := map[string]*os.File{}
	dirs := map[string]struct {
		entries []os.DirEntry
		done    bool
		dirPath string
	}{}
	nextH := 0

	send := func(pktType byte, payload []byte) {
		hdr := make([]byte, 5)
		binary.BigEndian.PutUint32(hdr[0:4], uint32(1+len(payload)))
		hdr[4] = pktType
		_, _ = w.Write(hdr)
		if len(payload) > 0 {
			_, _ = w.Write(payload)
		}
	}
	sendStatus := func(reqID, code uint32, msg string) {
		var b []byte
		b = appendU32(b, reqID)
		b = appendU32(b, code)
		b = appendStr(b, msg)
		b = appendStr(b, "en")
		send(sftpStatus, b)
	}
	encodeAttrs := func(info os.FileInfo) []byte {
		var b []byte
		flags := sftpAttrSize | sftpAttrPermissions | sftpAttrACModTime
		b = appendU32(b, flags)
		b = appendU64(b, uint64(info.Size()))
		perm := uint32(0o100600)
		if info.IsDir() {
			perm = 0o040700
		}
		b = appendU32(b, perm)
		mt := uint32(info.ModTime().Unix())
		b = appendU32(b, mt)
		b = appendU32(b, mt)
		return b
	}

	defer func() {
		for _, f := range files {
			_ = f.Close()
		}
	}()

	for {
		var lb [4]byte
		if _, err := io.ReadFull(r, lb[:]); err != nil {
			return
		}
		n := binary.BigEndian.Uint32(lb[:])
		body := make([]byte, n)
		if _, err := io.ReadFull(r, body); err != nil {
			return
		}
		pktType := body[0]
		rest := body[1:]

		if pktType == sftpInit {
			var b []byte
			b = appendU32(b, 3)
			send(sftpVersion, b)
			continue
		}
		reqID, rest, err := readU32(rest)
		if err != nil {
			return
		}

		switch pktType {
		case sftpStat:
			p, _, _ := readStr(rest)
			info, err := os.Stat(filepath.FromSlash(p))
			if err != nil {
				code := uint32(4)
				if os.IsNotExist(err) {
					code = sftpFXNoSuchFile
				}
				sendStatus(reqID, code, err.Error())
				continue
			}
			var b []byte
			b = appendU32(b, reqID)
			b = append(b, encodeAttrs(info)...)
			send(sftpAttrs, b)

		case sftpOpendir:
			p, _, _ := readStr(rest)
			entries, err := os.ReadDir(filepath.FromSlash(p))
			if err != nil {
				code := uint32(4)
				if os.IsNotExist(err) {
					code = sftpFXNoSuchFile
				}
				sendStatus(reqID, code, err.Error())
				continue
			}
			nextH++
			hid := "d" + strconv.Itoa(nextH)
			dirs[hid] = struct {
				entries []os.DirEntry
				done    bool
				dirPath string
			}{entries: entries, dirPath: p}
			var b []byte
			b = appendU32(b, reqID)
			b = appendStr(b, hid)
			send(sftpHandle, b)

		case sftpReaddir:
			hid, _, _ := readStr(rest)
			d, ok := dirs[hid]
			if !ok || d.done {
				sendStatus(reqID, sftpFXEOF, "eof")
				continue
			}
			d.done = true
			dirs[hid] = d
			var b []byte
			b = appendU32(b, reqID)
			b = appendU32(b, uint32(len(d.entries)))
			for _, e := range d.entries {
				info, _ := e.Info()
				b = appendStr(b, e.Name())
				b = appendStr(b, e.Name())
				b = append(b, encodeAttrs(info)...)
			}
			send(sftpName, b)

		case sftpOpen:
			p, rest, _ := readStr(rest)
			pflags, _, _ := readU32(rest)
			var flags int
			if pflags&sftpFlagWrite != 0 {
				flags = os.O_RDWR
				if pflags&sftpFlagCreate != 0 {
					flags |= os.O_CREATE
				}
				if pflags&sftpFlagTrunc != 0 {
					flags |= os.O_TRUNC
				}
			} else {
				flags = os.O_RDONLY
			}
			f, err := os.OpenFile(filepath.FromSlash(p), flags, 0o600)
			if err != nil {
				sendStatus(reqID, 4, err.Error())
				continue
			}
			nextH++
			hid := "f" + strconv.Itoa(nextH)
			files[hid] = f
			var b []byte
			b = appendU32(b, reqID)
			b = appendStr(b, hid)
			send(sftpHandle, b)

		case sftpRead:
			hid, rest, _ := readStr(rest)
			off := int64(binary.BigEndian.Uint64(rest[:8]))
			length := binary.BigEndian.Uint32(rest[8:12])
			f, ok := files[hid]
			if !ok {
				sendStatus(reqID, 4, "bad handle")
				continue
			}
			buf := make([]byte, length)
			n, err := f.ReadAt(buf, off)
			if n == 0 && err == io.EOF {
				sendStatus(reqID, sftpFXEOF, "eof")
				continue
			}
			if err != nil && err != io.EOF {
				sendStatus(reqID, 4, err.Error())
				continue
			}
			var b []byte
			b = appendU32(b, reqID)
			b = appendBytes(b, buf[:n])
			send(sftpData, b)

		case sftpWrite:
			hid, rest, _ := readStr(rest)
			off := int64(binary.BigEndian.Uint64(rest[:8]))
			dlen, dataRest, _ := readU32(rest[8:])
			f, ok := files[hid]
			if !ok {
				sendStatus(reqID, 4, "bad handle")
				continue
			}
			if _, err := f.WriteAt(dataRest[:dlen], off); err != nil {
				sendStatus(reqID, 4, err.Error())
				continue
			}
			sendStatus(reqID, sftpFXOK, "ok")

		case sftpClose:
			hid, _, _ := readStr(rest)
			if f, ok := files[hid]; ok {
				_ = f.Close()
				delete(files, hid)
			}
			delete(dirs, hid)
			sendStatus(reqID, sftpFXOK, "ok")

		case sftpMkdir:
			p, _, _ := readStr(rest)
			_ = os.MkdirAll(filepath.FromSlash(p), 0o700)
			sendStatus(reqID, sftpFXOK, "ok")

		case sftpRemove:
			p, _, _ := readStr(rest)
			_ = os.Remove(filepath.FromSlash(p))
			sendStatus(reqID, sftpFXOK, "ok")

		case sftpRename:
			oldP, rest, _ := readStr(rest)
			newP, _, _ := readStr(rest)
			if err := os.Rename(filepath.FromSlash(oldP), filepath.FromSlash(newP)); err != nil {
				sendStatus(reqID, 4, err.Error())
				continue
			}
			sendStatus(reqID, sftpFXOK, "ok")

		default:
			sendStatus(reqID, 8, "unsupported")
		}
	}
}

var _ = json.Marshal
var _ = path.Clean
