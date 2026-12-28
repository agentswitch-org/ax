package backup

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/session"
)

func TestAWSGetObjectSigningExample(t *testing.T) {
	// AWS S3 REST API SigV4 example (2013-05-24), including its public example credentials.
	s := s3Store{region: "us-east-1", accessKey: "AKIAIOSFODNN7EXAMPLE", secretKey: "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY", nowFn: func() time.Time { return time.Date(2013, 5, 24, 0, 0, 0, 0, time.UTC) }}
	req := httptest.NewRequest("GET", "https://examplebucket.s3.amazonaws.com/test.txt", nil)
	req.Header.Set("Range", "bytes=0-9")
	if err := s.signRequest(req, "/test.txt", nil, nil); err != nil {
		t.Fatal(err)
	}
	const want = "AWS4-HMAC-SHA256 Credential=AKIAIOSFODNN7EXAMPLE/20130524/us-east-1/s3/aws4_request, SignedHeaders=host;range;x-amz-content-sha256;x-amz-date, Signature=f0e8bdb87c964420e857bd35b5d6ed310bd44f0170aba48dd91039c6036bdb41"
	if got := req.Header.Get("Authorization"); got != want {
		t.Errorf("AWS signature mismatch: %s", got)
	}
}

func TestS3PrefixPaginationAndRangeContracts(t *testing.T) {
	for _, mode := range []string{"complete", "missing", "repeated", "ignored", "short", "wrong-offset", "long"} {
		t.Run(mode, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if !strings.HasPrefix(r.URL.EscapedPath(), "/custom%20gateway/bucket") {
					t.Errorf("lost endpoint prefix: %s", r.URL)
				}
				if r.URL.Query().Has("list-type") {
					token := r.URL.Query().Get("continuation-token")
					if token != "" && token != "x +/=" {
						t.Errorf("wrong continuation token %q", token)
					}
					page, next := 1, "x +/="
					if mode == "missing" {
						next = ""
					}
					if token != "" {
						page = 2
					}
					fmt.Fprintf(w, `<ListBucketResult><IsTruncated>%t</IsTruncated><NextContinuationToken>%s</NextContinuationToken><Contents><Key>root/%d.axbak</Key><Size>8</Size></Contents></ListBucketResult>`, page == 1 || mode == "repeated", next, page)
					return
				}
				if r.Method == "HEAD" {
					w.Header().Set("Content-Length", "8")
					return
				}
				if mode == "ignored" {
					fmt.Fprint(w, "12345678")
					return
				}
				cr, data := "bytes 0-7/8", "12345678"
				switch mode {
				case "wrong-offset":
					cr = "bytes 1-8/9"
				case "short":
					data = "123"
				case "long":
					data += "9"
				}
				w.Header().Set("Content-Range", cr)
				w.WriteHeader(206)
				fmt.Fprint(w, data)
			}))
			defer srv.Close()
			st := &s3Store{bucket: "bucket", prefix: "root", endpoint: srv.URL + "/custom%20gateway/", pathStyle: true, client: srv.Client(), nowFn: time.Now}
			_, canon, err := st.objectURL("root/a b.axbak", nil)
			if err != nil || canon != "/custom%20gateway/bucket/root/a%20b.axbak" {
				t.Fatalf("canonical path = %q, err=%v", canon, err)
			}
			if mode == "complete" || mode == "missing" || mode == "repeated" {
				ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
				defer cancel()
				objs, err := st.List(ctx)
				if mode == "complete" {
					if err != nil || len(objs) != 2 || objs[0].Name == objs[1].Name {
						t.Fatalf("listing = %v, %v", objs, err)
					}
				} else if err == nil || !strings.Contains(err.Error(), "continuation token") {
					t.Fatalf("accepted incomplete listing: %v %v", objs, err)
				}
				return
			}
			ra, _, err := st.OpenReaderAt(t.Context(), "1.axbak")
			if err != nil {
				t.Fatal(err)
			}
			defer ra.Close()
			if n, err := ra.ReadAt(make([]byte, 3), 0); err == nil || n != 0 {
				t.Fatalf("accepted bad range: n=%d err=%v", n, err)
			}
		})
	}
}

func TestWatermarkScopeAndSidecars(t *testing.T) {
	a := s3Store{bucket: "test", prefix: "backups", endpoint: "https://one.invalid", profile: "a"}
	b := a
	b.endpoint = "https://two.invalid"
	k := watermarkKey(&a, CreateOptions{})
	if k == watermarkKey(&b, CreateOptions{}) {
		t.Fatal("different endpoints share a watermark")
	}
	for _, opts := range []CreateOptions{{NoNative: true}, {IncludeMedia: true}, {MaxMediaBytes: 11}} {
		if k == watermarkKey(&a, opts) {
			t.Fatalf("ignored export options: %+v", opts)
		}
	}
	dir := t.TempDir()
	t.Setenv("XDG_STATE_HOME", dir)
	for _, spec := range []struct{ format, file string }{{"opencode", "data.db-wal"}, {"grok", "usage.json"}, {"antigravity", "conversations/s1.db-wal"}} {
		s := session.Session{Details: session.Details{ID: "s1"}, Format: spec.format, Database: filepath.Join(dir, "data.db"), File: filepath.Join(dir, "updates.jsonl")}
		prior := currentWatermark(s)
		p := filepath.Join(dir, spec.file)
		if err := os.MkdirAll(filepath.Dir(p), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("changed"), 0600); err != nil {
			t.Fatal(err)
		}
		if currentWatermark(s) == prior {
			t.Errorf("missed %s", p)
		}
	}
}

type replyStream struct{ *bytes.Reader }

func (r replyStream) Write(b []byte) (int, error) { return len(b), nil }
func (r replyStream) Close() error                { return nil }
func sftpReply(kind byte, words ...uint32) *sftpClient {
	b := binary.BigEndian.AppendUint32(nil, uint32(1+len(words)*4))
	b = append(b, kind)
	for _, v := range words {
		b = binary.BigEndian.AppendUint32(b, v)
	}
	return &sftpClient{tr: replyStream{bytes.NewReader(b)}}
}
func TestSFTPSubsystemAndProtocol(t *testing.T) {
	for _, suffix := range []string{"", "/"} {
		u, _ := url.Parse("sftp://user@vault:22" + suffix)
		s, err := newSFTPStore(u)
		if err != nil {
			t.Fatal(err)
		}
		args := s.sshArgs()
		if !slices.Equal(args[len(args)-4:], []string{"-s", "--", "user@vault", "sftp"}) {
			t.Fatalf("ssh argv: %q", args)
		}
		if got, err := s.remotePath("a.axbak"); err != nil || got != suffix+"a.axbak" {
			t.Fatalf("suffix %q: %q %v", suffix, got, err)
		}
	}
	u, _ := url.Parse("sftp://vault/a.axbak")
	dir, key := splitObjectURI(u)
	if dir != "sftp://vault/" || key != "a.axbak" {
		t.Fatalf("split root: %s %s", dir, key)
	}
	if err := sftpReply(sftpVersion, 4).handshake(); err == nil {
		t.Fatal("accepted SFTP v4")
	}
	for _, f := range []func(*sftpClient) error{func(c *sftpClient) error { return c.closeHandle("file") }, func(c *sftpClient) error { return c.rename("old", "new") }} {
		for _, c := range []*sftpClient{sftpReply(sftpData, 1, 0), sftpReply(sftpStatus, 9, 0), sftpReply(sftpStatus, 1, 4, 0, 0)} {
			if err := f(c); err == nil {
				t.Fatal("accepted invalid SFTP completion")
			}
		}
	}
	for _, c := range []*sftpClient{sftpReply(sftpStatus, 1, sftpFXEOF, 0, 0), sftpReply(sftpData, 1, 0), sftpReply(sftpData, 1, 4, 123)} {
		if _, err := c.readRange("file", 0, 3); err == nil {
			t.Fatal("accepted short/oversized read")
		}
	}
}

// Replay framed v3 replies, then drop the transport at the end of the stream.
func sftpReplay(frames ...[]byte) *sftpStore {
	return newSFTPStoreWithDialer("sftp://vault/backups", "/backups", func(context.Context) (sftpTransport, error) {
		raw := sftpFrame(sftpVersion, 3, nil)
		for _, frame := range frames {
			raw = append(raw, frame...)
		}
		return replyStream{bytes.NewReader(raw)}, nil
	})
}

func sftpFrame(kind byte, id uint32, payload []byte) []byte {
	b := appendU32(nil, uint32(5+len(payload)))
	b = append(b, kind)
	return append(appendU32(b, id), payload...)
}

func TestSFTPListingRequiresProtocolEOF(t *testing.T) {
	handle := sftpFrame(sftpHandle, 1, appendStr(nil, "dir"))
	entry := func(name string, mode uint32) []byte {
		b := appendStr(appendStr(appendU32(nil, 1), name), name)
		return sftpFrame(sftpName, 2, appendU32(appendU32(b, sftpAttrPermissions), mode))
	}
	status := func(id, code uint32) []byte {
		return sftpFrame(sftpStatus, id, appendStr(appendStr(appendU32(nil, code), ""), "en"))
	}
	page := entry("one.axbak", 0o100600)
	for _, tc := range []struct {
		name   string
		frames [][]byte
		want   int
	}{
		{"drop before first page", [][]byte{handle}, -1},
		{"drop after first page", [][]byte{handle, page}, -1},
		{"drop after status header", [][]byte{handle, page, status(3, sftpFXEOF)[:4]}, -1},
		{"drop in subdirectory", [][]byte{handle, entry("host", 0o040700), status(3, sftpFXEOF), status(4, sftpFXOK), sftpFrame(sftpHandle, 5, appendStr(nil, "child"))}, -1},
		{"empty", [][]byte{handle, status(2, sftpFXEOF), status(3, sftpFXOK)}, 0},
		{"complete", [][]byte{handle, page, status(3, sftpFXEOF), status(4, sftpFXOK)}, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			objects, err := sftpReplay(tc.frames...).List(t.Context())
			if tc.want < 0 {
				if err != io.ErrUnexpectedEOF || len(objects) != 0 {
					t.Fatalf("interrupted listing = %v, %v", objects, err)
				}
			} else if err != nil || len(objects) != tc.want || (tc.want == 1 && objects[0].Name != "one.axbak") {
				t.Fatalf("completed listing = %v, %v", objects, err)
			}
		})
	}
}

func TestSFTPReadAtDistinguishesTruncationFromFileEOF(t *testing.T) {
	attrs := sftpFrame(sftpAttrs, 1, appendU64(appendU32(nil, sftpAttrSize), 4))
	handle := sftpFrame(sftpHandle, 2, appendStr(nil, "file"))
	part := sftpFrame(sftpData, 3, appendStr(nil, "ab"))
	for _, tc := range []struct {
		name   string
		frames [][]byte
	}{
		{"drop before data", [][]byte{attrs, handle}},
		{"drop after short data", [][]byte{attrs, handle, part}},
		{"early protocol EOF", [][]byte{attrs, handle, part, sftpFrame(sftpStatus, 4, appendStr(appendStr(appendU32(nil, sftpFXEOF), ""), "en"))}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, size, err := sftpReplay(tc.frames...).OpenReaderAt(t.Context(), "one.axbak")
			if err != nil {
				t.Fatal(err)
			}
			defer r.Close()
			var buf [4]byte
			if n, err := r.ReadAt(buf[:], 0); n != 0 || err != io.ErrUnexpectedEOF {
				t.Fatalf("truncated read = %d, %v", n, err)
			}
			if n, err := r.ReadAt(buf[:], size); n != 0 || err != io.EOF {
				t.Fatalf("read at logical EOF = %d, %v", n, err)
			}
		})
	}
}

func TestExplicitFromWinsAndFileStoreConfinesObjects(t *testing.T) {
	cwd, dir := t.TempDir(), t.TempDir()
	t.Chdir(cwd)
	for _, root := range []string{cwd, dir} {
		var data bytes.Buffer
		if _, err := WriteArchive(&data, Manifest{BackupID: "archive", Hostname: root}, nil); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, "same.axbak"), data.Bytes(), 0600); err != nil {
			t.Fatal(err)
		}
	}
	cfg := config.Config{Backups: []config.BackupLocation{{Name: "store", URI: dir}}}
	m, _, err := Inspect(t.Context(), cfg, "same.axbak", "store", FilterOptions{}, nil)
	if err != nil || m.Hostname != dir {
		t.Fatalf("selected %q: %v", m.Hostname, err)
	}
	if err := os.Symlink(filepath.Join(cwd, "same.axbak"), filepath.Join(dir, "link.axbak")); err == nil {
		if _, _, err := Inspect(t.Context(), cfg, "link.axbak", "store", FilterOptions{}, nil); err == nil {
			t.Fatal("read outside configured store")
		}
	}
}
