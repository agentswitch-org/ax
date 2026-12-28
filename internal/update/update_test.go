package update

import (
	"archive/tar"
	"archive/zip"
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
		h := &tar.Header{Name: name, Typeflag: tar.TypeReg, Mode: 0o755, Size: 3}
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

func zipArchive(t *testing.T, entries ...struct {
	name string
	mode os.FileMode
	body string
}) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for _, e := range entries {
		h := &zip.FileHeader{Name: e.name, Method: zip.Deflate}
		mode := e.mode
		if mode == 0 {
			mode = 0o755
		}
		h.SetMode(mode)
		w, err := zw.CreateHeader(h)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write([]byte(e.body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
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

type roundTripFunc func(*http.Request) (*http.Response, error)

func (fn roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) { return fn(req) }

func releaseClient(t *testing.T, payload []byte, sum string) *http.Client {
	t.Helper()
	return releaseClientFor(t, "ax_1.1.0_linux_amd64.tar.gz", payload, sum)
}

func releaseClientFor(t *testing.T, name string, payload []byte, sum string) *http.Client {
	t.Helper()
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

	// Windows targets fetch .zip archives and check digests identically.
	winZip := zipArchive(t, struct {
		name string
		mode os.FileMode
		body string
	}{name: "ax.exe", body: "win"})
	winClient := releaseClientFor(t, "ax_1.1.0_windows_amd64.zip", winZip, hash(winZip))
	wr, err := getRelease(t.Context(), winClient, "")
	if err != nil {
		t.Fatal(err)
	}
	winInfo := Info{Protocol: 1, OS: "windows", Arch: "amd64", Distribution: "release", Version: "v1.0.0"}
	if data, err := wr.download(t.Context(), winClient, winInfo, false); err != nil || !bytes.Equal(data, winZip) {
		t.Fatalf("windows zip release: %v", err)
	}
}

func TestRateLimitFallbackStillVerifiesChecksums(t *testing.T) {
	payload := archive(t, "ax")
	const name = "ax_1.1.0_linux_amd64.tar.gz"
	const dlBase = webBase + "/releases/download/v1.1.0/"
	client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		switch req.URL.String() {
		case api + "/releases/latest":
			return &http.Response{StatusCode: http.StatusForbidden, Body: io.NopCloser(strings.NewReader("rate limited"))}, nil
		case webBase + "/releases/latest":
			return &http.Response{
				StatusCode: http.StatusFound,
				Header:     http.Header{"Location": []string{webBase + "/releases/tag/v1.1.0"}},
				Body:       io.NopCloser(strings.NewReader("")),
			}, nil
		case dlBase + "checksums.txt":
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(hash(payload) + "  " + name + "\n"))}, nil
		case dlBase + name:
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(bytes.NewReader(payload))}, nil
		default:
			return nil, fmt.Errorf("unexpected request %s", req.URL)
		}
	})}
	r, err := getRelease(t.Context(), client, "")
	if err != nil || r.Tag != "v1.1.0" || !r.noAPIDigests {
		t.Fatalf("fallback release: %+v %v", r, err)
	}
	data, err := r.download(t.Context(), client, installed(), false)
	if err != nil || !bytes.Equal(data, payload) {
		t.Fatalf("fallback download: %v", err)
	}
	// Strip Authorization header on redirect and reject non-GitHub hosts.
	req, _ := http.NewRequest(http.MethodGet, "https://objects.githubusercontent.com/asset", nil)
	req.Header.Set("Authorization", "Bearer secret")
	if err := githubClient().CheckRedirect(req, nil); err != nil {
		t.Fatalf("objects.githubusercontent.com rejected: %v", err)
	}
	if req.Header.Get("Authorization") != "" {
		t.Fatal("Authorization header leaked across redirect")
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
	// Zip extraction rejects traversal, nested paths, symlinks, duplicates, empty bodies, and missing ax.exe.
	validZip := zipArchive(t, struct {
		name string
		mode os.FileMode
		body string
	}{name: "ax.exe", body: "ok"})
	var extracted bytes.Buffer
	if err := extractZip(validZip, &extracted); err != nil || extracted.String() != "ok" {
		t.Fatalf("valid zip failed: %v %q", err, extracted.String())
	}
	for _, entries := range [][]struct {
		name string
		mode os.FileMode
		body string
	}{
		{{name: "README.md", body: "hi"}},
		{{name: "../ax.exe", body: "bad"}},
		{{name: "dir/ax.exe", body: "bad"}},
		{{name: "ax.exe", body: ""}},
		{{name: "ax.exe", mode: os.ModeSymlink | 0o777, body: "target"}},
		{{name: "ax.exe", body: "a"}, {name: "ax.exe", body: "b"}},
	} {
		if err := extractZip(zipArchive(t, entries...), io.Discard); err == nil {
			t.Errorf("accepted unsafe zip %+v", entries)
		}
	}
	for _, url := range []string{"http://release-assets.githubusercontent.com/x", "https://other.example/x", "https://github.com.example/x"} {
		req, _ := http.NewRequest(http.MethodGet, url, nil)
		if githubClient().CheckRedirect(req, nil) == nil {
			t.Errorf("accepted redirect to %s", url)
		}
	}
}

func TestWindowsPathAndLayoutHelpers(t *testing.T) {
	localApp := `C:\Users\Alice\AppData\Local`
	root, ok := windowsVersionsRoot(`C:\Users\Alice\AppData\Local\ax\versions\0.8.6\ax.exe`, localApp)
	if !ok || root != `C:\Users\Alice\AppData\Local\ax\versions` {
		t.Fatalf("windowsVersionsRoot valid: ok=%v root=%q", ok, root)
	}
	for _, bad := range []string{
		`C:\Users\Alice\bin\ax.exe`,
		`C:\Users\Alice\AppData\Local\ax\versions\0.8.6\sub\ax.exe`,
		`C:\Users\Alice\AppData\Local\ax\versions\..\ax.exe`,
		`C:\Users\Alice\AppData\Local\ax\versions\0.8.6\other.exe`,
	} {
		if _, ok := windowsVersionsRoot(bad, localApp); ok {
			t.Errorf("accepted non-side-by-side path %q", bad)
		}
	}
	gotPath := rewriteWindowsPath(
		`C:\Windows\System32;C:\Users\Alice\AppData\Local\ax\versions\0.8.5;C:\Tools;C:\Users\Alice\AppData\Local\ax\versions\0.8.6\`,
		`C:\Users\Alice\AppData\Local\ax\versions\0.8.6`,
		`C:\Users\Alice\AppData\Local\ax\versions`,
	)
	wantPath := `C:\Users\Alice\AppData\Local\ax\versions\0.8.6;C:\Windows\System32;C:\Tools`
	if gotPath != wantPath {
		t.Fatalf("rewriteWindowsPath = %q, want %q", gotPath, wantPath)
	}
	if !windowsForbiddenDir(`C:\Program Files\ax\ax.exe`, []string{`C:\Program Files`}) ||
		!windowsForbiddenDir(`C:\Users\Alice\scoop\shims\ax.exe`, nil) ||
		windowsForbiddenDir(`C:\Users\Alice\AppData\Local\ax\versions\0.8.6\ax.exe`, []string{`C:\Windows`, `C:\Program Files`}) {
		t.Fatal("windowsForbiddenDir classification wrong")
	}
}

func TestReplacementRollbackAndFailureAtomicity(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ax")
	if err := os.WriteFile(path, []byte("old"), 0o755); err != nil {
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
	lock, err := os.OpenFile(path+".update-lock", os.O_CREATE|os.O_RDWR, 0o600)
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
	if err := os.WriteFile(path+".previous", []byte("bad"), 0o600); err != nil {
		t.Fatal(err)
	}
	if applyTest(back) == nil || verify(t.Context(), path, i.Version) != nil {
		t.Fatal("corrupt rollback accepted")
	}
	if err := os.WriteFile(path+".previous", []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := applyTest(back); err != nil {
		t.Fatal(err)
	}
	var held string
	if verify(t.Context(), path, "v1.0.0") != nil || axdir.ReadJSON(holdPathFor(path), &held) != nil || held != "v1.1.0" {
		t.Fatalf("rollback did not hold release: %q", held)
	}
}

func TestHomebrewCheckAndDelegation(t *testing.T) {
	origBrew, origProbe := runBrewUpgrade, probeLocalAX
	t.Cleanup(func() { runBrewUpgrade, probeLocalAX = origBrew, origProbe })

	brewInfo := Info{Protocol: 1, OS: "darwin", Arch: "arm64", Distribution: "release", Version: "v1.0.0", ManagedBy: "homebrew"}
	if msg, mgr := inspectInstall(brewInfo, "/opt/homebrew/Caskroom/ax/1.0.0/ax", "/opt/homebrew/bin/ax", "/Users/alice"); mgr != "homebrew" || !strings.Contains(msg, "ax update") {
		t.Fatalf("homebrew detection: %q %q", msg, mgr)
	}
	if _, mgr := inspectInstall(brewInfo, "/opt/homebrew/Caskroom/ax-rc/1.0.0/ax", "/opt/homebrew/bin/ax", "/Users/alice"); mgr != "homebrew-rc" {
		t.Fatalf("homebrew-rc detection: %q", mgr)
	}

	client := releaseClient(t, archive(t, "ax"), hash(archive(t, "ax")))
	brewCalled := ""
	runBrewUpgrade = func(_ context.Context, cask string, _ io.Writer) error {
		brewCalled = cask
		return nil
	}
	probeLocalAX = func(context.Context) (Info, error) {
		return Info{Protocol: 1, Version: "v1.1.0", Distribution: "release"}, nil
	}

	// Automatic check must NOT invoke brew.
	r, err := runHomebrew(t.Context(), client, brewInfo, options{channel: "stable", automatic: true})
	if err != nil || r.Status != "available" || brewCalled != "" {
		t.Fatalf("auto homebrew check: %+v err=%v brew=%q", r, err, brewCalled)
	}
	// Manual check reports available without invoking brew.
	r, err = runHomebrew(t.Context(), client, brewInfo, options{channel: "stable", check: true})
	if err != nil || r.Status != "available" || brewCalled != "" {
		t.Fatalf("manual homebrew check: %+v err=%v brew=%q", r, err, brewCalled)
	}
	// Manual upgrade delegates to brew upgrade --cask agentswitch-org/ax/ax.
	r, err = runHomebrew(t.Context(), client, brewInfo, options{channel: "stable"})
	if err != nil || r.Status != "updated" || r.Current.Version != "v1.1.0" || brewCalled != "agentswitch-org/ax/ax" {
		t.Fatalf("manual homebrew upgrade: %+v err=%v brew=%q", r, err, brewCalled)
	}
	// Rejects unsupported flags on Homebrew.
	if _, err := runHomebrew(t.Context(), client, brewInfo, options{rollback: true}); err == nil {
		t.Fatal("accepted --rollback on Homebrew")
	}
	if _, err := runHomebrew(t.Context(), client, brewInfo, options{tag: "v1.1.0"}); err == nil {
		t.Fatal("accepted --version on Homebrew")
	}
}

func TestUpdateNoticeAndBackoff(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("AX_OFFLINE", "")
	rel := installed()
	src := Info{Protocol: 1, OS: "linux", Arch: "amd64", Distribution: "source", Version: "v1.0.0"}

	if n := noticeFor(src, Status{Latest: "v1.1.0"}); n != nil {
		t.Fatalf("source build got notice: %+v", n)
	}
	if n := noticeFor(rel, Status{Latest: "v1.1.0"}); n == nil || n.Kind != "available" || !strings.Contains(n.Message, "v1.1.0") {
		t.Fatalf("available notice: %+v", n)
	}
	if n := noticeFor(rel, Status{Installed: "v1.1.0", Latest: "v1.1.0"}); n == nil || n.Kind != "updated" || !strings.Contains(n.Message, "restart") {
		t.Fatalf("updated notice: %+v", n)
	}
	paused := rel
	paused.Paused = "v1.1.0"
	if n := noticeFor(paused, Status{Latest: "v1.1.0"}); n != nil {
		t.Fatalf("rolled-back release got notice: %+v", n)
	}

	now := time.Now()
	if err := SaveStatus(Status{CheckedAt: now, State: "error", Message: "offline"}); err != nil {
		t.Fatal(err)
	}
	cfg := config.Config{}
	if due(cfg, now.Add(30*time.Minute)) || !due(cfg, now.Add(65*time.Minute)) {
		t.Fatal("error retry backoff should wait 1 hour")
	}
	if err := SaveStatus(Status{CheckedAt: now, State: "current"}); err != nil {
		t.Fatal(err)
	}
	if due(cfg, now.Add(12*time.Hour)) || !due(cfg, now.Add(25*time.Hour)) {
		t.Fatal("normal cadence should wait 24 hours")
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
	// Local auto-update is enabled by default for release builds.
	if !due(cfg, now) {
		t.Fatal("expected auto-update due by default")
	}
	if autoTargetsConfigured(cfg, Info{Distribution: "source", Version: "v1.0.0"}) {
		t.Fatal("source build with no hosts must not run auto-update")
	}
	if !autoTargetsConfigured(cfg, installed()) {
		t.Fatal("release build must be eligible for auto-update by default")
	}
	off := false
	cfg.AutoUpdate = &off
	if due(cfg, now) {
		t.Fatal("auto_update = false ignored")
	}
	cfg.AutoUpdateHosts = []string{"demo"}
	if !due(cfg, now) {
		t.Fatal("host-only opt-in ignored")
	}
	if err := axdir.WriteJSON(axdir.StatePath("update-check"), true); err != nil {
		t.Fatal(err)
	}
	if due(cfg, now.Add(time.Hour)) || !due(cfg, now.Add(25*time.Hour)) {
		t.Fatal("automatic cadence with legacy stamp")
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
	for _, args := range [][]string{
		{"--host="},
		{"--host", "--rollback"},
		{"--host", "a", "--all"},
		{"--host", "a", "--all-hosts"},
		{"--all", "--all-hosts"},
		{"--check", "--rollback"},
		{"--channel", "canary"},
		{"--channel", "canary", "--check", "--all"},
		{"--version", "v1.0.0-rc.1"},
		{"--host", "peer", "extra"},
	} {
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

func TestRunRepeatedHostFlags(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.toml")
	if err := os.WriteFile(cfgPath, []byte("offline = true\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AX_CONFIG", cfgPath)
	t.Setenv("XDG_STATE_HOME", dir)

	// Invalid second --host must still fail with exit 2.
	if code := Run([]string{"--host", "good", "--host", "--bad", "--check"}, io.Discard, io.Discard); code != 2 {
		t.Fatalf("invalid repeated --host exited %d, want 2", code)
	}
	// Multiple valid --host flags execute in batch mode and deduplicate repeats.
	var out bytes.Buffer
	code := Run([]string{"--host", "alpha", "--host", "beta", "--host", "alpha", "--check", "--json"}, &out, io.Discard)
	if code != 1 {
		t.Fatalf("offline repeated --host exited %d, want 1; out=%s", code, out.String())
	}
	var batch batchResult
	if err := json.Unmarshal(out.Bytes(), &batch); err != nil {
		t.Fatalf("decode batchResult: %v; raw=%s", err, out.String())
	}
	if len(batch.Results) != 2 || batch.Results[0].Host != "alpha" || batch.Results[1].Host != "beta" {
		t.Fatalf("unexpected batch results: %+v", batch.Results)
	}
}

func TestReplacePreSwapIdentityAndCancellation(t *testing.T) {
	newFixture := func(t *testing.T) (string, Info, transfer, []byte) {
		t.Helper()
		path := filepath.Join(t.TempDir(), "ax")
		if err := os.WriteFile(path, []byte("old"), 0o755); err != nil {
			t.Fatal(err)
		}
		payload := archive(t, "ax")
		i := installed()
		req := transfer{From: i, To: "v1.1.0", Size: len(payload), Digest: hash(payload)}
		return path, i, req, payload
	}

	t.Run("rejects executable replaced before swap", func(t *testing.T) {
		path, i, req, payload := newFixture(t)
		swapped := false
		opts := replacePlatformOptions{
			stagePattern: ".ax-stage-*.exe",
			swap: func(stageName, dst string) error {
				swapped = true
				return swapExecutableRenameAside(stageName, dst)
			},
		}
		verify := func(_ context.Context, file, tag string) error {
			if file == path && tag == "v1.0.0" {
				// Simulate concurrent binary replacement right before backup/swap.
				alt := path + ".concurrent"
				if err := os.WriteFile(alt, []byte("other"), 0o755); err != nil {
					return err
				}
				return os.Rename(alt, path)
			}
			return nil
		}
		_, err := replaceWith(t.Context(), path, func() Info { return i }, verify, req, payload, opts)
		if err == nil || !strings.Contains(err.Error(), "executable changed during update") {
			t.Fatalf("expected executable changed error, got %v", err)
		}
		if swapped {
			t.Fatal("swap was invoked despite pre-swap executable change")
		}
		got, err := os.ReadFile(path)
		if err != nil || string(got) != "other" {
			t.Fatalf("unexpected binary after aborted swap: %q (%v)", got, err)
		}
	})

	t.Run("aborts on context cancellation before swap", func(t *testing.T) {
		path, i, req, payload := newFixture(t)
		ctx, cancel := context.WithCancel(t.Context())
		swapped := false
		opts := replacePlatformOptions{
			stagePattern: ".ax-stage-*.exe",
			swap: func(stageName, dst string) error {
				swapped = true
				return swapExecutableRenameAside(stageName, dst)
			},
		}
		verify := func(_ context.Context, file, tag string) error {
			if file == path && tag == "v1.0.0" {
				cancel()
			}
			return nil
		}
		_, err := replaceWith(ctx, path, func() Info { return i }, verify, req, payload, opts)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled, got %v", err)
		}
		if swapped {
			t.Fatal("swap ran after cancellation")
		}
	})
}

func TestReplaceRenameAsideSwapAndRollback(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "ax.exe")
	if err := os.WriteFile(path, []byte("old"), 0o755); err != nil {
		t.Fatal(err)
	}
	// Pre-populate an unrelated user file at path+".old"; rename-aside swap
	// must never delete or overwrite it.
	unrelatedOld := path + ".old"
	if err := os.WriteFile(unrelatedOld, []byte("user-backup"), 0o600); err != nil {
		t.Fatal(err)
	}

	i := Info{Protocol: 1, OS: "windows", Arch: "amd64", Distribution: "release", Version: "v1.0.0"}
	payload := zipArchive(t, struct {
		name string
		mode os.FileMode
		body string
	}{name: "ax.exe", body: "new"})
	cur := func() Info { return i }
	verify := func(_ context.Context, file, tag string) error {
		data, err := os.ReadFile(file)
		if err != nil || string(data) != map[string]string{"v1.0.0": "old", "v1.1.0": "new"}[tag] {
			return errors.New("wrong executable")
		}
		return nil
	}
	opts := replacePlatformOptions{
		stagePattern: ".ax-stage-*.exe",
		chmodStage:   false,
		swap:         swapExecutableRenameAside,
	}
	req := transfer{From: i, To: "v1.1.0", Size: len(payload), Digest: hash(payload)}
	if got, err := replaceWith(t.Context(), path, cur, verify, req, payload, opts); err != nil || got != "v1.1.0" {
		t.Fatalf("rename-aside upgrade failed: got=%q err=%v", got, err)
	}
	if verify(t.Context(), path, "v1.1.0") != nil || verify(t.Context(), path+".previous", "v1.0.0") != nil {
		t.Fatal("unexpected contents after rename-aside upgrade")
	}
	if got, err := os.ReadFile(unrelatedOld); err != nil || string(got) != "user-backup" {
		t.Fatalf("unrelated %s modified or removed: %q (%v)", unrelatedOld, got, err)
	}

	// Failed stage rename must restore the displaced executable back into place.
	if err := swapExecutableRenameAside(filepath.Join(dir, "missing-stage.exe"), path); err == nil {
		t.Fatal("expected error when stage file is missing")
	}
	if verify(t.Context(), path, "v1.1.0") != nil {
		t.Fatal("displaced executable was not restored after failed stage rename")
	}

	// Rollback through the same rename-aside path restores v1.0.0 and writes hold file.
	i.Version = "v1.1.0"
	back := transfer{From: i, Rollback: true}
	if got, err := replaceWith(t.Context(), path, cur, verify, back, nil, opts); err != nil || got != "v1.0.0" {
		t.Fatalf("rename-aside rollback failed: got=%q err=%v", got, err)
	}
	var held string
	if verify(t.Context(), path, "v1.0.0") != nil || axdir.ReadJSON(holdPathFor(path), &held) != nil || held != "v1.1.0" {
		t.Fatalf("rollback did not restore binary and hold v1.1.0: held=%q", held)
	}
	if got, err := os.ReadFile(unrelatedOld); err != nil || string(got) != "user-backup" {
		t.Fatalf("unrelated %s modified or removed after rollback: %q (%v)", unrelatedOld, got, err)
	}
}
