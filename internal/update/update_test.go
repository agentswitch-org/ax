package update

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/axdir"
	"github.com/agentswitch-org/ax/internal/config"
)

func installed() Info {
	return Info{Protocol: 1, OS: "linux", Arch: "amd64", Distribution: "release", Version: "v1.0.0"}
}

func archive(t *testing.T, names ...string) []byte {
	t.Helper()
	var buf bytes.Buffer
	g := gzip.NewWriter(&buf)
	tarw := tar.NewWriter(g)
	for _, name := range names {
		h := &tar.Header{Name: name, Typeflag: tar.TypeReg, Mode: 0755, Size: 3}
		if name == "link" {
			h.Name, h.Typeflag, h.Linkname, h.Size = "ax", tar.TypeSymlink, "other", 0
		}
		if err := tarw.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
		if h.Size != 0 {
			if _, err := tarw.Write([]byte("new")); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := errors.Join(tarw.Close(), g.Close()); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

type fixtures map[string][]byte

func (f fixtures) RoundTrip(req *http.Request) (*http.Response, error) {
	data, ok := f[req.URL.String()]
	if !ok {
		return nil, fmt.Errorf("unexpected request %s", req.URL.Path)
	}
	return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewReader(data))}, nil
}

func releaseClient(t *testing.T, payload []byte, sum string) *http.Client {
	t.Helper()
	const name = "ax_1.1.0_linux_amd64.tar.gz"
	const base = "https://github.com/" + repo + "/releases/download/v1.1.0/"
	files := fixtures{base + name: payload, base + "checksums.txt": []byte(sum + "  " + name + "\n")}
	var assets []map[string]any
	for url, data := range files {
		assets = append(assets, map[string]any{"name": strings.TrimPrefix(url, base), "size": len(data), "digest": "sha256:" + hash(data)})
	}
	data, err := json.Marshal(map[string]any{"tag_name": "v1.1.0", "assets": assets})
	if err != nil {
		t.Fatal(err)
	}
	files[api+"/releases/latest"] = data
	return &http.Client{Transport: files}
}

func TestStableReleaseChecksEveryDigest(t *testing.T) {
	payload := archive(t, "ax")
	client := releaseClient(t, payload, hash(payload))
	r, err := getRelease(t.Context(), client, "")
	if err != nil {
		t.Fatal(err)
	}
	if data, err := r.download(t.Context(), client, installed(), false); err != nil || !bytes.Equal(data, payload) {
		t.Fatalf("valid release: %v", err)
	}
	t.Setenv("PATH", t.TempDir())
	if _, err := r.download(t.Context(), client, installed(), true); err == nil || !strings.Contains(err.Error(), "attestation") {
		t.Fatalf("missing gh accepted: %v", err)
	}
	client = releaseClient(t, payload, hash([]byte("unrelated")))
	r, err = getRelease(t.Context(), client, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.download(t.Context(), client, installed(), false); err == nil || !strings.Contains(err.Error(), "checksum") {
		t.Fatalf("bad checksum: %v", err)
	}
	for _, a := range r.Assets {
		if a.Name != "checksums.txt" {
			a.Digest = "sha256:" + strings.Repeat("1", 64)
			r.Assets[0] = a
			r.Assets = r.Assets[:1]
			if _, err := r.asset(t.Context(), client, a.Name, maxArchive); err == nil {
				t.Fatal("accepted bad GitHub digest")
			}
			break
		}
	}
}

func TestRejectInvalidReleaseAndUnsafeArchive(t *testing.T) {
	for _, s := range []string{"v1.2.3-rc.1", "v0.1.0-5-gabcdef0", "v1.2.3+tag", "v1.2", "1.2.3", "v1.2.3/other", ""} {
		if stable(s) {
			t.Errorf("not stable: %q", s)
		}
	}
	for _, body := range []string{`{"tag_name":"v1.0.0","draft":true}`, `{"tag_name":"v1.0.0","prerelease":true}`, `{"tag_name":"v1.0.0-rc.1"}`, `{`} {
		if _, err := getRelease(t.Context(), &http.Client{Transport: fixtures{api + "/releases/latest": []byte(body)}}, ""); err == nil {
			t.Fatalf("accepted %s", body)
		}
	}
	for _, names := range [][]string{{"link"}, {"../ax"}, {"other/ax"}, {"ax", "ax"}, {"README.md"}} {
		if err := extract(archive(t, names...), io.Discard); err == nil {
			t.Errorf("accepted archive %v", names)
		}
	}
	for _, url := range []string{"http://release-assets.githubusercontent.com/x", "https://other.example/x", "https://github.com.example/x"} {
		req, _ := http.NewRequest(http.MethodGet, url, nil)
		if githubClient().CheckRedirect(req, nil) == nil {
			t.Errorf("accepted redirect to %s", url)
		}
	}
}

func TestReplacementRollbackAndFailureAtomicity(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ax")
	if err := os.WriteFile(path, []byte("old"), 0755); err != nil {
		t.Fatal(err)
	}
	payload := archive(t, "ax")
	i := installed()
	cur := func() Info { return i }
	verify := func(_ context.Context, file, tag string) error {
		data, err := os.ReadFile(file)
		if err != nil || string(data) != map[string]string{"v1.0.0": "old", "v1.1.0": "new"}[tag] {
			return errors.New("wrong executable")
		}
		return nil
	}
	req := transfer{From: i, To: "v1.1.0", Size: len(payload), Digest: hash(payload)}
	applyTest := func(r transfer) error {
		_, err := replace(t.Context(), path, cur, verify, r, payload)
		return err
	}
	for _, change := range []func(*transfer){
		func(r *transfer) { r.From.Commit = "mismatch" },
		func(r *transfer) { r.Digest = "bad" },
		func(r *transfer) { r.Size++ },
		func(r *transfer) { r.To = "v0.9.9" },
		func(r *transfer) { r.To = "v1.0.0" },
		func(r *transfer) { r.To = "v2.0.0" },
		func(r *transfer) { r.From.Distribution = "source" },
	} {
		bad := req
		change(&bad)
		if applyTest(bad) == nil || verify(t.Context(), path, "v1.0.0") != nil {
			t.Fatalf("unsafe replacement: %+v", bad)
		}
	}
	lock, err := os.OpenFile(path+".update-lock", os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		t.Fatal(err)
	}
	if err := axdir.Lock(lock, false); err != nil {
		t.Fatal(err)
	}
	if err := applyTest(req); !errors.Is(err, axdir.ErrLocked) {
		t.Fatalf("concurrent update: %v", err)
	}
	lock.Close()
	if err := applyTest(req); err != nil {
		t.Fatal(err)
	}
	if verify(t.Context(), path, "v1.1.0") != nil || verify(t.Context(), path+".previous", "v1.0.0") != nil {
		t.Fatal("wrong replacement or backup")
	}
	i.Version = "v1.1.0"
	back := transfer{From: i, Rollback: true}
	if err := os.WriteFile(path+".previous", []byte("bad"), 0600); err != nil {
		t.Fatal(err)
	}
	if applyTest(back) == nil || verify(t.Context(), path, i.Version) != nil {
		t.Fatal("corrupt rollback accepted")
	}
	if err := os.WriteFile(path+".previous", []byte("old"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := applyTest(back); err != nil {
		t.Fatal(err)
	}
	var held string
	if verify(t.Context(), path, "v1.0.0") != nil || axdir.ReadJSON(path+".update-hold", &held) != nil || held != "v1.1.0" {
		t.Fatalf("rollback did not hold release: %q", held)
	}
}

func TestReceiverRejectsPartialOrUnexpectedInput(t *testing.T) {
	for _, tc := range []struct{ connection, input, want string }{
		{"", "", "expected an SSH update"},
		{"fixture", "not JSON\n", "invalid update header"},
		{"fixture", "{\"size\":-1}\n", "invalid transfer size"},
		{"fixture", "{\"size\":999999999}\n", "invalid transfer size"},
		{"fixture", "{\"size\":8}\nabc", "unexpected EOF"},
	} {
		t.Setenv("SSH_CONNECTION", tc.connection)
		var out bytes.Buffer
		if Receive(strings.NewReader(tc.input), &out) == 0 || !strings.Contains(out.String(), tc.want) {
			t.Fatalf("input %q: %s", tc.input, out.String())
		}
	}
}

func TestUpdatePolicy(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("AX_OFFLINE", "")
	t.Setenv("AX_RELEASE_TAG", "")
	cfg := config.Config{}
	now := time.Now()
	if due(cfg, now) {
		t.Fatal("enabled by default")
	}
	cfg.AutoUpdateHosts = []string{"demo"}
	if !due(cfg, now) {
		t.Fatal("host-only opt-in ignored")
	}
	if err := axdir.WriteJSON(axdir.StatePath("update-check"), true); err != nil {
		t.Fatal(err)
	}
	if due(cfg, now.Add(time.Hour)) || !due(cfg, now.Add(25*time.Hour)) {
		t.Fatal("automatic cadence")
	}
	cfg.Offline = true
	if due(cfg, now.Add(25*time.Hour)) {
		t.Fatal("automatic offline")
	}
	if _, err := run(t.Context(), nil, cfg, options{host: "demo", check: true}); err == nil || !strings.Contains(err.Error(), "offline") {
		t.Fatalf("offline probe: %v", err)
	}
	cfg.Offline = false
	t.Setenv("AX_OFFLINE", "1")
	if due(cfg, now.Add(25*time.Hour)) {
		t.Fatal("ignored AX_OFFLINE")
	}
	for _, args := range [][]string{{"--host="}, {"--host", "--rollback"}, {"--check", "--rollback"}, {"--channel", "canary"}, {"--version", "v1.0.0-rc.1"}, {"--host", "peer", "extra"}} {
		if code := Run(args, io.Discard, io.Discard); code != 2 {
			t.Errorf("%v exited %d", args, code)
		}
	}
	for kind, want := range map[string]string{"source": "make build", "go": "go install"} {
		i := installed()
		i.Distribution = kind
		if i.supported() || !strings.Contains(advice(i, "", "", ""), want) {
			t.Fatalf("wrong %s guidance", kind)
		}
	}
}
