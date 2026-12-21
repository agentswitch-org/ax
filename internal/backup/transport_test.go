package backup

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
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
		u, _ := url.Parse("sftp://user@space:22" + suffix)
		s, err := newSFTPStore(u)
		if err != nil {
			t.Fatal(err)
		}
		args := s.sshArgs()
		if !slices.Equal(args[len(args)-4:], []string{"-s", "--", "user@space", "sftp"}) {
			t.Fatalf("ssh argv: %q", args)
		}
		if got, err := s.remotePath("a.axbak"); err != nil || got != suffix+"a.axbak" {
			t.Fatalf("suffix %q: %q %v", suffix, got, err)
		}
	}
	u, _ := url.Parse("sftp://space/a.axbak")
	dir, key := splitObjectURI(u)
	if dir != "sftp://space/" || key != "a.axbak" {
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
