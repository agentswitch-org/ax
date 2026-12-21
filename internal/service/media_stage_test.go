package service

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"image"
	"image/png"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/session"
)

func TestIsProtectedMediaDir(t *testing.T) {
	home := filepath.Join(t.TempDir(), "UserHome")
	if err := os.MkdirAll(filepath.Join(home, "Documents", "proj"), 0o700); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name string
		home string
		path string
		want bool
	}{
		{"documents exact", home, filepath.Join(home, "Documents"), true},
		{"documents nested", home, filepath.Join(home, "Documents", "proj", "map.png"), true},
		{"desktop nested", home, filepath.Join(home, "Desktop", "shot.png"), true},
		{"downloads nested", home, filepath.Join(home, "Downloads", "clip.mp4"), true},
		{"case insensitive folder", home, filepath.Join(home, "DOCUMENTS", "proj", "a.png"), true},
		{"case insensitive desktop", home, filepath.Join(home, "desktop", "a.png"), true},
		{"tilde shorthand", home, "~/Documents/proj/map.png", true},
		{"trailing slash", home, filepath.Join(home, "Downloads") + string(filepath.Separator), true},
		{"home itself not protected", home, home, false},
		{"tilde alone not protected", home, "~", false},
		{"sibling prefix Documents2", home, filepath.Join(home, "Documents2", "a.png"), false},
		{"src folder not protected", home, filepath.Join(home, "src", "repo", "a.png"), false},
		{"relative path rejected", home, filepath.Join("Documents", "a.png"), false},
		{"empty home rejected", "", filepath.Join(home, "Documents", "a.png"), false},
		{"empty path rejected", home, "", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := IsProtectedMediaDir(tc.home, tc.path); got != tc.want {
				t.Fatalf("IsProtectedMediaDir(%q, %q) = %v, want %v", tc.home, tc.path, got, tc.want)
			}
		})
	}
}

func TestExtractMediaRefs(t *testing.T) {
	text := strings.Join([]string{
		`Here is the chart ![Plot](charts/plot.png) and link [View](<file:///work/art%20(1).png> "title").`,
		`Escaped ![Detail](/work/my\ photo\ \(2\).jpg) and nested [![Play](poster.jpg)](movie.webm).`,
		`Inline code ` + "`films/final.mp4`" + ` and ` + "`track.mp3`" + ` plus [Report](results.pdf).`,
		`Plain paths: file:///work/direct.webp, file://localhost/work/local.gif, sandbox:/mnt/data/gen.png, ~/Documents/roomba/map.png, and charts/plot.png.`,
		`Ignore external: ![ext](https://cdn.example/art.png) http://example.org/movie.mp4`,
		`Ignore unsafe: ![x](javascript:bad.png) [y](data:text/html,abc.jpg) ![z](//host/share.png) [w](file://remotehost/private.png)`,
		`Ignore non-media: notes.txt .env README.md .png foo/.jpg`,
		"```markdown",
		"![Fenced](/work/in-fence.png)",
		"file:///work/fenced.jpg",
		"```",
		"> ~~~",
		"> /work/quoted-fence.png",
		"> ~~~",
		"After fence: after/ok.svg!",
	}, "\n")

	got := ExtractMediaRefs(text)
	want := []string{
		"charts/plot.png",
		"/work/art (1).png",
		"/work/my photo (2).jpg",
		"movie.webm",
		"poster.jpg",
		"films/final.mp4",
		"track.mp3",
		"results.pdf",
		"/work/direct.webp",
		"/work/local.gif",
		"/mnt/data/gen.png",
		"~/Documents/roomba/map.png",
		"after/ok.svg",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("ExtractMediaRefs mismatch:\n got: %#v\nwant: %#v", got, want)
	}
}

func TestSharedMediaKeyParityVector(t *testing.T) {
	// Shared vector also asserted in internal/app/route_media_stage_test.mjs.
	const id = "31d0223e"
	const abs = "/Users/alice/Documents/roomba/map.png"
	const expected = "11d71609ec63bad774d27f5bc60718845dd4fc67e5c53d42384946d648772de4"
	want := fmt.Sprintf("%x", sha256.Sum256([]byte(id+"\x00"+abs)))
	if got := sharedMediaKey(id, abs); got != want || got != expected {
		t.Fatalf("sharedMediaKey = %s, sha256 = %s, expected = %s", got, want, expected)
	}
}

func makeSamplePNGBytes(t *testing.T, width, height int) []byte {
	t.Helper()
	img := image.NewNRGBA(image.Rect(0, 0, width, height))
	rng := rand.New(rand.NewPCG(11, 29))
	for i := 0; i < len(img.Pix); i += 4 {
		v := rng.Uint32()
		img.Pix[i], img.Pix[i+1], img.Pix[i+2], img.Pix[i+3] = byte(v), byte(v>>8), byte(v>>16), 255
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestStageSessionMediaLifecycleAndSecurity(t *testing.T) {
	stateDir := t.TempDir()
	homeDir := t.TempDir()
	outsideDir := t.TempDir()
	t.Setenv("XDG_STATE_HOME", stateDir)
	t.Setenv("HOME", homeDir)
	t.Setenv("USERPROFILE", homeDir)

	docsWork := filepath.Join(homeDir, "Documents", "roomba")
	chartsDir := filepath.Join(docsWork, "charts")
	srcWork := filepath.Join(homeDir, "src", "repo")
	for _, d := range []string{chartsDir, srcWork} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}

	pngBytes := []byte("\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDRsample-v1")
	jpgBytes := []byte{0xff, 0xd8, 0xff, 0xe0, 0x00, 0x10, 'J', 'F', 'I', 'F', 0x00}
	pdfBytes := []byte("%PDF-1.7\n1 0 obj\n<<>>\nendobj\n")

	relPlot := filepath.Join(chartsDir, "plot.png")
	absPhoto := filepath.Join(docsWork, "photo.jpg")
	uriDoc := filepath.Join(docsWork, "report (1).pdf")
	tildeImg := filepath.Join(docsWork, "trace.png")
	fakePNG := filepath.Join(docsWork, "fake.png")
	nonMedia := filepath.Join(docsWork, "notes.txt")
	unprotectedImg := filepath.Join(srcWork, "local.png")
	outsideImg := filepath.Join(outsideDir, "secret.png")
	oversizedImg := filepath.Join(docsWork, "huge.png")

	files := map[string][]byte{
		relPlot:        pngBytes,
		absPhoto:       jpgBytes,
		uriDoc:         pdfBytes,
		tildeImg:       pngBytes,
		fakePNG:        []byte("SECRET=1 not a png"),
		nonMedia:       []byte("plain text"),
		unprotectedImg: pngBytes,
		outsideImg:     pngBytes,
	}
	for p, data := range files {
		if err := os.WriteFile(p, data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	// Create an oversized file (> MaxMediaBytes) with a valid PNG header.
	bigF, err := os.OpenFile(oversizedImg, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := bigF.Write(pngBytes); err != nil {
		_ = bigF.Close()
		t.Fatal(err)
	}
	if err := bigF.Truncate(MaxMediaBytes + 1); err != nil {
		_ = bigF.Close()
		t.Fatal(err)
	}
	if err := bigF.Close(); err != nil {
		t.Fatal(err)
	}

	escapeLink := filepath.Join(docsWork, "escape.png")
	if err := os.Symlink(outsideImg, escapeLink); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	dirLink := filepath.Join(docsWork, "outlink")
	if err := os.Symlink(outsideDir, dirLink); err != nil {
		t.Skipf("dir symlinks unavailable: %v", err)
	}
	internalLink := filepath.Join(docsWork, "alias.png")
	if err := os.Symlink(relPlot, internalLink); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}

	sess := session.Session{
		Details: session.Details{ID: "sess-stage-1", Harness: "pi", Dir: docsWork},
	}
	fileURI := "file://" + strings.ReplaceAll(filepath.ToSlash(uriDoc), " ", "%20")
	if !strings.HasPrefix(fileURI, "file:///") {
		fileURI = "file:///" + strings.TrimPrefix(fileURI, "file://")
	}
	turns := []session.NormTurn{
		{
			Seq:  1,
			Role: "assistant",
			Text: fmt.Sprintf(
				"![Plot](charts/plot.png)\n[Photo](%s)\n[Report](<%s>)\n![Fake](fake.png) ![Big](huge.png) ![Esc](escape.png) ![DirEsc](outlink/secret.png) ![Alias](alias.png) notes.txt %s",
				absPhoto, fileURI, unprotectedImg,
			),
			Trace: []session.TraceItem{
				{Kind: "tool", Output: "wrote ~/Documents/roomba/trace.png"},
			},
		},
	}

	protected := func(p string) bool { return IsProtectedMediaDir(homeDir, p) }
	res, err := StageSessionMediaWithOptions(sess, turns, MediaStageOptions{
		IsProtected: protected,
		SkipPrune:   true,
	})
	if err != nil {
		t.Fatalf("StageSessionMediaWithOptions: %v", err)
	}
	// On Windows file:///C:/... produces /C:/... in normalizeExtractedRef,
	// so handle uriDoc portably by checking the 3 non-URI + optional URI target.
	wantStaged := 4
	if runtime.GOOS == "windows" {
		wantStaged = 3
	}
	if res.Staged != wantStaged || res.Skipped != 0 {
		t.Fatalf("first stage = %+v, want staged=%d skipped=0", res, wantStaged)
	}

	stageDir := filepath.Join(stateDir, "ax", "session-media")
	if runtime.GOOS != "windows" {
		if di, err := os.Stat(stageDir); err != nil || di.Mode().Perm() != 0o700 {
			t.Fatalf("stage dir mode = %v, err = %v, want 0700", di.Mode().Perm(), err)
		}
	}

	checkStaged := func(abs string, wantData []byte) {
		t.Helper()
		f := sharedMediaFile(sess.ID, abs)
		if f == nil {
			t.Fatalf("sharedMediaFile(%q, %q) returned nil", sess.ID, abs)
		}
		defer f.Close()
		gotData, err := os.ReadFile(filepath.Join(stageDir, sharedMediaKey(sess.ID, abs)))
		if err != nil || !bytes.Equal(gotData, wantData) {
			t.Fatalf("staged bytes for %q mismatch: err=%v len=%d", abs, err, len(gotData))
		}
		if runtime.GOOS != "windows" {
			fi, err := f.Stat()
			if err != nil || fi.Mode().Perm() != 0o600 {
				t.Fatalf("staged file mode = %v, err = %v, want 0600", fi.Mode().Perm(), err)
			}
		}
	}
	checkStaged(relPlot, pngBytes)
	checkStaged(absPhoto, jpgBytes)
	checkStaged(tildeImg, pngBytes)
	if runtime.GOOS != "windows" {
		checkStaged(uriDoc, pdfBytes)
	}

	// Disallowed targets must never have staged copies.
	for _, blocked := range []string{fakePNG, nonMedia, unprotectedImg, outsideImg, oversizedImg, escapeLink, filepath.Join(dirLink, "secret.png"), internalLink} {
		if _, err := os.Lstat(filepath.Join(stageDir, sharedMediaKey(sess.ID, blocked))); !os.IsNotExist(err) {
			t.Fatalf("disallowed path %q was staged (err=%v)", blocked, err)
		}
	}

	// Second call must be a fast idempotent skip with zero rewrites.
	res2, err := StageSessionMediaWithOptions(sess, turns, MediaStageOptions{
		IsProtected: protected,
		SkipPrune:   true,
	})
	if err != nil {
		t.Fatalf("second stage: %v", err)
	}
	if res2.Staged != 0 || res2.Skipped != wantStaged {
		t.Fatalf("second stage = %+v, want staged=0 skipped=%d", res2, wantStaged)
	}

	// Editing the original must invalidate the stale copy and re-stage cleanly.
	updatedPNG := []byte("\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDRsample-v2-updated")
	if err := os.WriteFile(relPlot, updatedPNG, 0o600); err != nil {
		t.Fatal(err)
	}
	future := time.Now().Add(5 * time.Second).Truncate(time.Second)
	if err := os.Chtimes(relPlot, future, future); err != nil {
		t.Fatal(err)
	}
	if sharedMediaFile(sess.ID, relPlot) != nil {
		t.Fatal("sharedMediaFile served stale copy after original was modified")
	}

	res3, err := StageSessionMediaWithOptions(sess, turns, MediaStageOptions{
		IsProtected: protected,
		SkipPrune:   true,
	})
	if err != nil {
		t.Fatalf("third stage after edit: %v", err)
	}
	if res3.Staged != 1 || res3.Skipped != wantStaged-1 {
		t.Fatalf("third stage = %+v, want staged=1 skipped=%d", res3, wantStaged-1)
	}
	checkStaged(relPlot, updatedPNG)
}

func TestStageSessionMediaOpenAndThumbnail(t *testing.T) {
	stateDir := t.TempDir()
	homeDir := t.TempDir()
	t.Setenv("XDG_STATE_HOME", stateDir)
	t.Setenv("HOME", homeDir)
	t.Setenv("USERPROFILE", homeDir)

	docsWork := filepath.Join(homeDir, "Documents", "roomba")
	if err := os.MkdirAll(docsWork, 0o700); err != nil {
		t.Fatal(err)
	}
	pngData := makeSamplePNGBytes(t, 1024, 512)
	imgPath := filepath.Join(docsWork, "floorplan.png")
	if err := os.WriteFile(imgPath, pngData, 0o600); err != nil {
		t.Fatal(err)
	}

	sess := session.Session{
		Details: session.Details{ID: "sess-thumb-1", Harness: "omp", Dir: docsWork, Last: time.Now().UTC()},
	}
	turns := []session.NormTurn{{Seq: 1, Role: "assistant", Text: "Saved ![Map](floorplan.png)"}}
	res, err := StageSessionMediaWithOptions(sess, turns, MediaStageOptions{
		IsProtected: func(p string) bool { return IsProtectedMediaDir(homeDir, p) },
		SkipPrune:   true,
	})
	if err != nil || res.Staged != 1 {
		t.Fatalf("stage = %+v, err = %v", res, err)
	}

	// Simulate launchd TCC blocking open(2) on the original while lstat(2) still works.
	if runtime.GOOS != "windows" && os.Geteuid() != 0 {
		if err := os.Chmod(imgPath, 0o000); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(imgPath, 0o600) })
	}

	svc := New(Options{
		LoadConfig: func() (config.Config, error) { return config.Default(), nil },
		Mux:        mux.New("none"),
		IndexSessions: func(config.Config) []session.Session {
			return []session.Session{sess}
		},
	})

	thumb, err := svc.OpenSessionMediaWithOptions(t.Context(), sess.ID, "floorplan.png", MediaOpenOptions{Thumbnail: true})
	if err != nil {
		t.Fatalf("OpenSessionMediaWithOptions(Thumbnail): %v", err)
	}
	defer func() { _ = thumb.Close() }()

	cfg, format, err := image.DecodeConfig(bytes.NewReader(thumb.Data))
	if err != nil || format != "jpeg" || thumb.ContentType != "image/jpeg" || cfg.Width != 640 || cfg.Height != 320 || len(thumb.Data) >= len(pngData)/2 {
		t.Fatalf("unexpected thumbnail: %dx%d format=%q ct=%q bytes=%d/%d err=%v", cfg.Width, cfg.Height, format, thumb.ContentType, len(thumb.Data), len(pngData), err)
	}
	if thumb.Name != "floorplan.png" {
		t.Fatalf("thumbnail Name = %q, want floorplan.png", thumb.Name)
	}

	full, err := svc.OpenSessionMedia(t.Context(), sess.ID, "floorplan.png")
	if err != nil {
		t.Fatalf("OpenSessionMedia(full): %v", err)
	}
	defer func() { _ = full.Close() }()
	if full.Size != int64(len(pngData)) || full.ContentType != "image/png" {
		t.Fatalf("unexpected full staged media: size=%d ct=%q", full.Size, full.ContentType)
	}
}

func TestStageSessionMediaMaxFilesPrefersNewestTurns(t *testing.T) {
	stateDir := t.TempDir()
	homeDir := t.TempDir()
	t.Setenv("XDG_STATE_HOME", stateDir)
	t.Setenv("HOME", homeDir)
	t.Setenv("USERPROFILE", homeDir)

	docsWork := filepath.Join(homeDir, "Documents", "caps")
	if err := os.MkdirAll(docsWork, 0o700); err != nil {
		t.Fatal(err)
	}
	pngBytes := []byte("\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR")
	oldImg := filepath.Join(docsWork, "old.png")
	newImg := filepath.Join(docsWork, "new.png")
	for _, p := range []string{oldImg, newImg} {
		if err := os.WriteFile(p, pngBytes, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	sess := session.Session{Details: session.Details{ID: "sess-cap", Dir: docsWork}}
	turns := []session.NormTurn{
		{Seq: 1, Role: "assistant", Text: "![old](old.png)"},
		{Seq: 2, Role: "assistant", Text: "![new](new.png)"},
	}
	res, err := StageSessionMediaWithOptions(sess, turns, MediaStageOptions{
		IsProtected: func(p string) bool { return IsProtectedMediaDir(homeDir, p) },
		MaxFiles:    1,
		SkipPrune:   true,
	})
	if err != nil || res.Staged != 1 {
		t.Fatalf("stage = %+v, err = %v", res, err)
	}
	if f := sharedMediaFile(sess.ID, newImg); f == nil {
		t.Fatal("expected newest turn image to be staged under MaxFiles=1")
	} else {
		_ = f.Close()
	}
	if f := sharedMediaFile(sess.ID, oldImg); f != nil {
		_ = f.Close()
		t.Fatal("expected older turn image to be deferred under MaxFiles=1")
	}
}

func TestPruneOrphanedSessionMedia(t *testing.T) {
	stateDir := t.TempDir()
	homeDir := t.TempDir()
	t.Setenv("XDG_STATE_HOME", stateDir)
	t.Setenv("HOME", homeDir)
	t.Setenv("USERPROFILE", homeDir)

	docsWork := filepath.Join(homeDir, "Documents", "prune")
	if err := os.MkdirAll(docsWork, 0o700); err != nil {
		t.Fatal(err)
	}
	pngBytes := []byte("\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR")
	liveImg := filepath.Join(docsWork, "live.png")
	deletedImg := filepath.Join(docsWork, "deleted.png")
	editedImg := filepath.Join(docsWork, "edited.png")
	manualImg := filepath.Join(docsWork, "manual.png")
	for _, p := range []string{liveImg, deletedImg, editedImg, manualImg} {
		if err := os.WriteFile(p, pngBytes, 0o600); err != nil {
			t.Fatal(err)
		}
	}

	sess := session.Session{Details: session.Details{ID: "sess-prune", Dir: docsWork}}
	turns := []session.NormTurn{{Seq: 1, Role: "assistant", Text: "live.png deleted.png edited.png"}}
	res, err := StageSessionMediaWithOptions(sess, turns, MediaStageOptions{
		IsProtected: func(p string) bool { return IsProtectedMediaDir(homeDir, p) },
		SkipPrune:   true,
	})
	if err != nil || res.Staged != 3 {
		t.Fatalf("stage = %+v, err = %v", res, err)
	}

	stageDir := filepath.Join(stateDir, "ax", "session-media")
	// Add an externally placed copy with no .meta sidecar: must never be deleted.
	manualKey := sharedMediaKey(sess.ID, manualImg)
	if err := os.WriteFile(filepath.Join(stageDir, manualKey), pngBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	// Add a stale temporary file (>1h old): should be cleaned up.
	staleTmp := filepath.Join(stageDir, ".ax-stage-stale")
	if err := os.WriteFile(staleTmp, []byte("partial"), 0o600); err != nil {
		t.Fatal(err)
	}
	twoHoursAgo := time.Now().Add(-2 * time.Hour)
	if err := os.Chtimes(staleTmp, twoHoursAgo, twoHoursAgo); err != nil {
		t.Fatal(err)
	}

	// Delete one original and modify another.
	if err := os.Remove(deletedImg); err != nil {
		t.Fatal(err)
	}
	later := time.Now().Add(10 * time.Second).Truncate(time.Second)
	if err := os.Chtimes(editedImg, later, later); err != nil {
		t.Fatal(err)
	}

	pruneOrphanedSessionMediaBounded(stageDir)

	exists := func(name string) bool {
		_, err := os.Lstat(filepath.Join(stageDir, name))
		return err == nil
	}
	liveKey := sharedMediaKey(sess.ID, liveImg)
	delKey := sharedMediaKey(sess.ID, deletedImg)
	editKey := sharedMediaKey(sess.ID, editedImg)

	if !exists(liveKey) || !exists(liveKey+sessionMediaMetaSuffix) {
		t.Fatal("live matching staged copy was pruned")
	}
	if !exists(manualKey) {
		t.Fatal("externally placed staged copy without .meta was pruned")
	}
	if exists(delKey) || exists(delKey+sessionMediaMetaSuffix) {
		t.Fatal("orphaned staged copy for deleted original was not pruned")
	}
	if exists(editKey) || exists(editKey+sessionMediaMetaSuffix) {
		t.Fatal("stale staged copy for edited original was not pruned")
	}
	if exists(".ax-stage-stale") {
		t.Fatal("stale temporary staging file was not pruned")
	}
}

func TestPruneOldUploadsPreservesReferencedAndDeletesUnreferenced(t *testing.T) {
	uploadDir := t.TempDir()
	transcriptDir := t.TempDir()

	oldRefName := "aabbccddeeff-roomba.png"
	oldTitleName := "112233445566-title.jpg"
	oldArchivedName := "77889900aabb-archived.png"
	oldUnrefName := "ffeeddccbbaa-orphan.png"
	freshUnrefName := "1234567890ab-fresh.png"

	oldTime := time.Now().Add(-uploadRetainAge - 24*time.Hour)
	freshTime := time.Now().Add(-time.Hour)

	for name, mt := range map[string]time.Time{
		oldRefName:      oldTime,
		oldTitleName:    oldTime,
		oldArchivedName: oldTime,
		oldUnrefName:    oldTime,
		freshUnrefName:  freshTime,
	} {
		p := filepath.Join(uploadDir, name)
		if err := os.WriteFile(p, []byte("img"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(p, mt, mt); err != nil {
			t.Fatal(err)
		}
	}

	// Place oldRefName right across the 64 KiB read chunk boundary to verify overlap scanning.
	transcriptPath := filepath.Join(transcriptDir, "active.jsonl")
	padding := bytes.Repeat([]byte("x"), (64<<10)-5)
	payload := append(padding, []byte(filepath.Join(uploadDir, oldRefName)+"\n")...)
	if err := os.WriteFile(transcriptPath, payload, 0o600); err != nil {
		t.Fatal(err)
	}
	archivedPath := filepath.Join(transcriptDir, "archived.jsonl")
	if err := os.WriteFile(archivedPath, []byte(filepath.Join(uploadDir, oldArchivedName)+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	now := time.Now().UTC()
	sessions := []session.Session{
		{Details: session.Details{ID: "s-active", Last: now}, File: transcriptPath},
		{Details: session.Details{ID: "s-title", Title: "Check " + oldTitleName, Last: now}},
		{Details: session.Details{ID: "s-archived", Archived: true, Last: now}, File: archivedPath},
	}

	// Fail-safe check: nil loader must not delete anything.
	pruneOldUploadsBounded(uploadDir, nil)
	if _, err := os.Stat(filepath.Join(uploadDir, oldUnrefName)); err != nil {
		t.Fatal("nil session loader pruned upload without verification")
	}

	pruneOldUploadsBounded(uploadDir, func() []session.Session { return sessions })

	exists := func(name string) bool {
		_, err := os.Stat(filepath.Join(uploadDir, name))
		return err == nil
	}
	for _, keep := range []string{oldRefName, oldTitleName, freshUnrefName} {
		if !exists(keep) {
			t.Fatalf("expected upload %q to be preserved", keep)
		}
	}
	for _, gone := range []string{oldUnrefName, oldArchivedName} {
		if exists(gone) {
			t.Fatalf("expected unreferenced/archived-only stale upload %q to be pruned", gone)
		}
	}
}

func TestRouteExtensionNodeStageInteropWithGoSharedMediaFile(t *testing.T) {
	nodeBin, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not available")
	}
	stateDir := t.TempDir()
	homeDir := t.TempDir()
	t.Setenv("XDG_STATE_HOME", stateDir)
	t.Setenv("HOME", homeDir)
	t.Setenv("USERPROFILE", homeDir)

	docsWork := filepath.Join(homeDir, "Documents", "interop")
	if err := os.MkdirAll(docsWork, 0o700); err != nil {
		t.Fatal(err)
	}
	pngData := makeSamplePNGBytes(t, 1024, 512)
	imgPath := filepath.Join(docsWork, "map.png")
	if err := os.WriteFile(imgPath, pngData, 0o600); err != nil {
		t.Fatal(err)
	}

	routePath, err := filepath.Abs(filepath.Join("..", "app", "pi", "route.ts"))
	if err != nil {
		t.Fatal(err)
	}
	argsJSON, err := json.Marshal(map[string]any{
		"routePath": routePath,
		"sessionId": "interop-sess-1",
		"cwd":       docsWork,
		"home":      homeDir,
		"stateDir":  stateDir,
		"text":      "Generated ![Map](map.png)",
	})
	if err != nil {
		t.Fatal(err)
	}
	script := `
import { pathToFileURL } from 'node:url';
const cfg = JSON.parse(process.argv[1]);
const mod = await import(pathToFileURL(cfg.routePath).href);
const out = mod.stageMediaFromTexts({
  sessionId: cfg.sessionId,
  cwd: cfg.cwd,
  texts: [cfg.text],
  home: cfg.home,
  stateDir: cfg.stateDir,
  platform: 'darwin',
});
process.stdout.write(JSON.stringify(out));
`
	cmd := exec.Command(nodeBin, "--input-type=module", "-e", script, string(argsJSON))
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("node stageMediaFromTexts failed: %v\n%s", err, out)
	}
	var res struct {
		Staged  int `json:"staged"`
		Skipped int `json:"skipped"`
	}
	if err := json.Unmarshal(out, &res); err != nil || res.Staged != 1 {
		t.Fatalf("unexpected node output %q (err=%v)", out, err)
	}

	// Go's sharedMediaFile MUST accept the copy staged by Node.js (including mtime check on APFS/ext4/NTFS).
	f := sharedMediaFile("interop-sess-1", imgPath)
	if f == nil {
		t.Fatal("Go sharedMediaFile rejected file staged by pi/route.ts")
	}
	_ = f.Close()

	sess := session.Session{
		Details: session.Details{ID: "interop-sess-1", Harness: "pi", Dir: docsWork, Last: time.Now().UTC()},
	}
	svc := New(Options{
		LoadConfig: func() (config.Config, error) { return config.Default(), nil },
		Mux:        mux.New("none"),
		IndexSessions: func(config.Config) []session.Session {
			return []session.Session{sess}
		},
	})
	thumb, err := svc.OpenSessionMediaWithOptions(t.Context(), sess.ID, "map.png", MediaOpenOptions{Thumbnail: true})
	if err != nil {
		t.Fatalf("OpenSessionMediaWithOptions after Node stage: %v", err)
	}
	_ = thumb.Close()
	if thumb.ContentType != "image/jpeg" || thumb.Size <= 0 || thumb.Size >= int64(len(pngData)) {
		t.Fatalf("unexpected thumbnail from Node-staged copy: ct=%q size=%d", thumb.ContentType, thumb.Size)
	}
}
