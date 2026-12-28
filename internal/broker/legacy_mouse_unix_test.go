//go:build darwin || linux

package broker

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"charm.land/cvt"
	"github.com/creack/pty"
	"github.com/google/uuid"
)

func runLegacyFilterStream(stream []byte, chunkSize int) []byte {
	f := newLegacyMouseFilter()
	var out bytes.Buffer
	for len(stream) > 0 {
		n := min(len(stream), chunkSize)
		if got := f.filter(stream[:n]); len(got) > 0 {
			out.Write(got)
		}
		stream = stream[n:]
	}
	if rem := f.flush(); len(rem) > 0 {
		out.Write(rem)
	}
	return out.Bytes()
}

func TestLegacyMouseFilterHeadersRestoreAndStreamingBoundaries(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want string
	}{
		{
			name: "ba3d2d20ea-full-paint-main",
			in:   "\x18\x1b[?2026l\x1b[?6l\x1b[r\x1b[?7h\x1b[?1004l\x1b[?1002l\x1b[?1003l\x1b[?1000h\x1b[?1006h\x1b[0m\x1b[2J\x1b[HSTART_TOK\x1b[?1l\x1b[?2004l\x1b[?2004h",
			want: "\x18\x1b[?2026l\x1b[?6l\x1b[r\x1b[?7h\x1b[?1004l\x1b[?1002l\x1b[?1003l" + mouseReset + "\x1b[0m\x1b[2J\x1b[HSTART_TOK\x1b[?1l\x1b[?2004l\x1b[?2004h",
		},
		{
			name: "acbe21dded-full-paint-alt-with-focus",
			in:   "\x18\x1b[?2026h\x1b[?6l\x1b[r\x1b[?7h\x1b[?1002l\x1b[?1003l\x1b[?1000h\x1b[?1006h\x1b[?1004h\x1b[?1049h\x1b[0m\x1b[2J\x1b[HSTART_TOK\x1b[?2026l",
			want: "\x18\x1b[?2026h\x1b[?6l\x1b[r\x1b[?7h\x1b[?1002l\x1b[?1003l" + mouseReset + "\x1b[?1004h\x1b[?1049h\x1b[0m\x1b[2J\x1b[HSTART_TOK\x1b[?2026l",
		},
		{
			name: "ba3d2d20ea-history-paint",
			in:   "\x18\x1b[?2026l\x1b[?6l\x1b[r\x1b[?25l\x1b[0m\x1b[2J\x1b[H\x1b[?1000h\x1b[?1006h\x1b[1;1Hhist-01",
			want: "\x18\x1b[?2026l\x1b[?6l\x1b[r\x1b[?25l\x1b[0m\x1b[2J\x1b[H" + mouseReset + "\x1b[1;1Hhist-01",
		},
		{
			name: "acbe21dded-history-paint",
			in:   "\x18\x1b[?2026h\x1b[?6l\x1b[r\x1b[?25l\x1b[0m\x1b[?1000h\x1b[?1006h\x1b[?1004h\x1b[1;1Hhist-01\x1b[0m\x1b[?2026l",
			want: "\x18\x1b[?2026h\x1b[?6l\x1b[r\x1b[?25l\x1b[0m" + mouseReset + "\x1b[?1004h\x1b[1;1Hhist-01\x1b[0m\x1b[?2026l",
		},
		{
			name: "restore-after-mouse-off-and-focus-restore",
			in:   "\x1b[?1000l\x1b[?1004lSTART_TOK\x1b[?1000h\x1b[?1006h\x1b[?1004h",
			want: "\x1b[?1000l\x1b[?1004lSTART_TOK\x1b[?1004h",
		},
		{
			name: "restore-after-combined-decrst-and-utf8-osc-dcs-apc",
			in:   "\x1b[?1000;1002;1003;1006l▛─界⌘─\x1b]8;;https://example.com\x1b\\link\x1b]8;;\x07\x1bP+q544e\x1b\\\x1b_Ga=q\x1b\\\x1b[?1000h\x1b[?1006h",
			want: "\x1b[?1000;1002;1003;1006l▛─界⌘─\x1b]8;;https://example.com\x1b\\link\x1b]8;;\x07\x1bP+q544e\x1b\\\x1b_Ga=q\x1b\\",
		},
		{
			name: "restore-after-alt-screen-ris-decstr",
			in:   "\x1b[?1049hALT\x1b[?1000h\x1b[?1006h\x1b[?1049lMAIN\x1b[?1000h\x1b[?1006h\x1bcRIS\x1b[?1000h\x1b[?1006h\x1b[!pSOFT\x1b[?1000h\x1b[?1006h",
			want: "\x1b[?1049hALT\x1b[?1049lMAIN\x1bcRIS\x1b[!pSOFT",
		},
		{
			name: "genuine-app-mouse-preserved-after-header-and-live",
			in:   "\x18\x1b[?2026h\x1b[?6l\x1b[r\x1b[?7h\x1b[?1002l\x1b[?1003l\x1b[?1000h\x1b[?1006h\x1b[?1004h\x1b[?1049hBODY\x1b[?1000h\x1b[?1006h\x1b[?2026l",
			want: "\x18\x1b[?2026h\x1b[?6l\x1b[r\x1b[?7h\x1b[?1002l\x1b[?1003l" + mouseReset + "\x1b[?1004h\x1b[?1049hBODY\x1b[?1000h\x1b[?1006h\x1b[?2026l",
		},
		{
			name: "genuine-app-mouse-direct-without-trigger",
			in:   "hello\x1b[?1000h\x1b[?1006hworld\x1b[?1002h\x1b[?1006h",
			want: "hello\x1b[?1000h\x1b[?1006hworld\x1b[?1002h\x1b[?1006h",
		},
		{
			name: "alt-on-plus-app-mouse-drops-only-appended-wheelmode",
			in:   "\x1b[?1049h\x1b[?1000h\x1b[?1006h\x1b[?1000h\x1b[?1006h",
			want: "\x1b[?1049h\x1b[?1000h\x1b[?1006h",
		},
		{
			name: "switch-to-x10-overlapping-prefix-preserves-x10",
			in:   "\x1b[?1002l\x1b[?1006l\x1b[?1000h\x1b[?1000h\x1b[?1006h",
			want: "\x1b[?1002l\x1b[?1006l\x1b[?1000h",
		},
		{
			name: "switch-to-1002-sgr-drops-appended-wheelmode",
			in:   "\x1b[?1000l\x1b[?1002h\x1b[?1006h\x1b[?1000h\x1b[?1006h",
			want: "\x1b[?1000l\x1b[?1002h\x1b[?1006h",
		},
		{
			name: "redundant-alt-screen-does-not-suppress-later-app-mouse",
			in:   "\x18\x1b[?2026h\x1b[?6l\x1b[r\x1b[?7h\x1b[?1002l\x1b[?1003l\x1b[?1000h\x1b[?1006h\x1b[?1049hBODY\x1b[?2026l\x1b[?1049h\x1b[?1000h\x1b[?1006h",
			want: "\x18\x1b[?2026h\x1b[?6l\x1b[r\x1b[?7h\x1b[?1002l\x1b[?1003l" + mouseReset + "\x1b[?1049hBODY\x1b[?2026l\x1b[?1049h\x1b[?1000h\x1b[?1006h",
		},
		{
			name: "interrupted-utf8-before-legacy-can-header",
			in:   "pre\xe2\x96\x18\x1b[?2026h\x1b[?6l\x1b[r\x1b[?7h\x1b[?1002l\x1b[?1003l\x1b[?1000h\x1b[?1006hOK",
			want: "pre\xe2\x96\x18\x1b[?2026h\x1b[?6l\x1b[r\x1b[?7h\x1b[?1002l\x1b[?1003l" + mouseReset + "OK",
		},
		{
			name: "eof-flush-preserves-unmatched-x10-prefix",
			in:   "\x1b[?1000l\x1b[?1000h",
			want: "\x1b[?1000l\x1b[?1000h",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			raw := []byte(tc.in)
			for _, size := range []int{1, 2, 3, 5, 7, 13, 16, len(raw)} {
				got := string(runLegacyFilterStream(raw, size))
				if got != tc.want {
					t.Fatalf("chunk size %d:\n got: %q\nwant: %q", size, got, tc.want)
				}
			}
			for split := 1; split < len(raw); split++ {
				f := newLegacyMouseFilter()
				var out bytes.Buffer
				out.Write(f.filter(raw[:split]))
				out.Write(f.filter(raw[split:]))
				out.Write(f.flush())
				if out.String() != tc.want {
					t.Fatalf("split %d:\n got: %q\nwant: %q", split, out.String(), tc.want)
				}
			}
		})
	}
}

func startMockSupervisorSocket(t *testing.T, handler func(net.Conn, request)) (id, runID string) {
	t.Helper()
	isolate(t)
	dir, err := runtimeDir(true)
	if err != nil {
		t.Fatal(err)
	}
	var rb [16]byte
	_, _ = rand.Read(rb[:])
	runID = hex.EncodeToString(rb[:])
	id = uuid.NewString()
	sockPath := filepath.Join(dir, runID+".sock")
	l, err := net.ListenUnix("unix", &net.UnixAddr{Name: sockPath, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(sockPath, 0600); err != nil {
		l.Close()
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	t.Cleanup(func() {
		l.Close()
		_ = os.Remove(sockPath)
		wg.Wait()
	})
	wg.Go(func() {
		for {
			conn, err := l.AcceptUnix()
			if err != nil {
				return
			}
			wg.Go(func() {
				defer conn.Close()
				var req request
				if readMessage(conn, &req) != nil {
					return
				}
				handler(conn, req)
			})
		}
	})
	return id, runID
}

func TestClientLegacyCapabilityNegotiationAndRawWebContracts(t *testing.T) {
	const (
		legacyPaint   = "\x18\x1b[?2026h\x1b[?6l\x1b[r\x1b[?7h\x1b[?1002l\x1b[?1003l\x1b[?1000h\x1b[?1006h\x1b[?1004h\x1b[0m\x1b[2J\x1b[HSTART_TOK\x1b[?2026l"
		legacyRestore = "\x1b[?1000lAFTER\x1b[?1000h\x1b[?1006h"
	)

	t.Run("legacy-always-capture-tty-vs-raw-open", func(t *testing.T) {
		id, runID := startMockSupervisorSocket(t, func(conn net.Conn, req request) {
			rep := viewerReply{Viewport: req.Op == "tty" && req.Viewport} // Mouse omitted (legacy!)
			rep.Info.ID, rep.Info.RunID = req.ID, req.RunID
			if writeMessage(conn, rep) != nil {
				return
			}
			_ = writeFrame(conn, []byte(legacyPaint))
			_ = writeFrame(conn, []byte(legacyRestore))
		})

		// Physical tty client negotiates legacy compatibility.
		ttyClient, err := openClient(t.Context(), request{Op: "tty", ID: id, RunID: runID, Cols: 80, Rows: 24, Viewport: true, Mouse: true})
		if err != nil {
			t.Fatal(err)
		}
		defer ttyClient.Close()
		if !ttyClient.viewport || ttyClient.mouseRouting || ttyClient.legacyMouse == nil {
			t.Fatalf("unexpected legacy tty caps: viewport=%v mouseRouting=%v legacyMouse=%v",
				ttyClient.viewport, ttyClient.mouseRouting, ttyClient.legacyMouse != nil)
		}
		ttyOut, err := io.ReadAll(ttyClient)
		if err != nil {
			t.Fatal(err)
		}
		if hasAnyMouseEnable(ttyOut) {
			t.Fatalf("legacy tty client leaked forced mouse enable: %q", ttyOut)
		}
		if !bytes.Contains(ttyOut, []byte(mouseReset)) || !bytes.Contains(ttyOut, []byte("START_TOK")) || !bytes.Contains(ttyOut, []byte("AFTER")) {
			t.Fatalf("legacy tty client corrupted output: %q", ttyOut)
		}

		// Raw/Web Open client against the same legacy supervisor stays completely untouched.
		rawClient, err := Open(t.Context(), id, runID, 80, 24)
		if err != nil {
			t.Fatal(err)
		}
		defer rawClient.Close()
		if rawClient.viewport || rawClient.mouseRouting || rawClient.legacyMouse != nil {
			t.Fatalf("raw Open client must never enable legacy mouse filter: viewport=%v mouse=%v legacy=%v",
				rawClient.viewport, rawClient.mouseRouting, rawClient.legacyMouse != nil)
		}
		rawOut, err := io.ReadAll(rawClient)
		if err != nil {
			t.Fatal(err)
		}
		if string(rawOut) != legacyPaint+legacyRestore {
			t.Fatalf("raw Open stream altered:\n got: %q\nwant: %q", rawOut, legacyPaint+legacyRestore)
		}
	})

	t.Run("legacy-always-capture-redraw", func(t *testing.T) {
		// Explicit Op:"redraw" (picker cancel / refresh) also neutralizes legacy forced wheelMode.
		id2, runID2 := startMockSupervisorSocket(t, func(conn net.Conn, req request) {
			rep := viewerReply{Viewport: req.Op == "tty" && req.Viewport}
			rep.Info.ID, rep.Info.RunID = req.ID, req.RunID
			if writeMessage(conn, rep) != nil {
				return
			}
			_ = writeFrame(conn, []byte(legacyPaint))
			var nextReq request
			if readMessage(conn, &nextReq) != nil {
				return
			}
			if nextReq.Op == "redraw" {
				// Use ba3d2d20ea-style legacy header on redraw too.
				baPaint := "\x18\x1b[?2026l\x1b[?6l\x1b[r\x1b[?7h\x1b[?1004l\x1b[?1002l\x1b[?1003l\x1b[?1000h\x1b[?1006h\x1b[0m\x1b[2J\x1b[HREDRAW_OK"
				_ = writeFrame(conn, []byte(baPaint))
				_ = writeFrame(conn, nil)
			}
		})
		redrawClient, err := openClient(t.Context(), request{Op: "tty", ID: id2, RunID: runID2, Cols: 80, Rows: 24, Viewport: true, Mouse: true})
		if err != nil {
			t.Fatal(err)
		}
		defer redrawClient.Close()
		firstOut := until(t, redrawClient, "START_TOK")
		if hasAnyMouseEnable([]byte(firstOut)) {
			t.Fatalf("initial legacy paint leaked mouse enable: %q", firstOut)
		}
		if err := redrawClient.mutate(request{Op: "redraw"}); err != nil {
			t.Fatalf("legacy Op:redraw failed: %v", err)
		}
		redrawOut := until(t, redrawClient, "REDRAW_OK")
		if hasAnyMouseEnable([]byte(redrawOut)) || !bytes.Contains([]byte(redrawOut), []byte(mouseReset)) {
			t.Fatalf("legacy Op:redraw leaked forced mouse enable: %q", redrawOut)
		}
	})

	t.Run("modern-server-passes-all-mouse-modes-untouched", func(t *testing.T) {
		id, runID := startMockSupervisorSocket(t, func(conn net.Conn, req request) {
			rep := viewerReply{Viewport: req.Viewport, Mouse: req.Viewport && req.Mouse}
			rep.Info.ID, rep.Info.RunID = req.ID, req.RunID
			if writeMessage(conn, rep) != nil {
				return
			}
			_ = writeFrame(conn, []byte(legacyPaint))
			_ = writeFrame(conn, []byte(legacyRestore))
		})
		c, err := openClient(t.Context(), request{Op: "tty", ID: id, RunID: runID, Cols: 80, Rows: 24, Viewport: true, Mouse: true})
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		if !c.viewport || !c.mouseRouting || c.legacyMouse != nil {
			t.Fatalf("modern server should not enable legacy filter: viewport=%v mouse=%v legacy=%v",
				c.viewport, c.mouseRouting, c.legacyMouse != nil)
		}
		got, err := io.ReadAll(c)
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != legacyPaint+legacyRestore {
			t.Fatalf("modern server bytes altered:\n got: %q\nwant: %q", got, legacyPaint+legacyRestore)
		}
	})

	t.Run("pre-viewport-legacy-server-untouched", func(t *testing.T) {
		id, runID := startMockSupervisorSocket(t, func(conn net.Conn, req request) {
			rep := viewerReply{} // Viewport:false, Mouse:false
			rep.Info.ID, rep.Info.RunID = req.ID, req.RunID
			if writeMessage(conn, rep) != nil {
				return
			}
			_ = writeFrame(conn, []byte(legacyRestore))
		})
		c, err := openClient(t.Context(), request{Op: "tty", ID: id, RunID: runID, Cols: 80, Rows: 24, Viewport: true, Mouse: true})
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		if c.viewport || c.mouseRouting || c.legacyMouse != nil {
			t.Fatalf("pre-viewport server enabled legacy filter: viewport=%v mouse=%v legacy=%v",
				c.viewport, c.mouseRouting, c.legacyMouse != nil)
		}
		got, err := io.ReadAll(c)
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != legacyRestore {
			t.Fatalf("pre-viewport stream altered: got %q want %q", got, legacyRestore)
		}
	})
}

func TestLegacyClientCatchUpRedrawNeutralizesWheelMode(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var wg sync.WaitGroup
		defer wg.Wait()
		local, peer := net.Pipe()
		defer peer.Close()
		c := newClientWithCaps(t.Context(), local, true, true, false, true)
		defer c.Close()

		var sendMu sync.Mutex
		writePeer := func(frame []byte) error {
			sendMu.Lock()
			defer sendMu.Unlock()
			return writeFrame(peer, frame)
		}
		redrawCh := make(chan struct{}, 1)
		wg.Go(func() {
			for {
				var req request
				if err := readMessage(peer, &req); err != nil {
					return
				}
				if req.Op == "redraw" {
					snap := []byte("\x18\x1b[?2026h\x1b[?6l\x1b[r\x1b[?7h\x1b[?1002l\x1b[?1003l\x1b[?1000h\x1b[?1006h\x1b[?1004h\x1b[0m\x1b[2J\x1b[HRECOVERED-LEGACY\x1b[?2026l")
					if writePeer(snap) != nil || writePeer(nil) != nil {
						return
					}
					redrawCh <- struct{}{}
					continue
				}
				if writePeer(nil) != nil {
					return
				}
			}
		})

		// Leave incomplete escape before overflow so catch-up reset is exercised.
		if err := writePeer([]byte("\x1b[?1000l\x1b[?100")); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		chunk := bytes.Repeat([]byte("Z"), 64<<10)
		for range 165 {
			if err := writePeer(chunk); err != nil {
				t.Fatal(err)
			}
		}

		vt := cvt.NewEmulator(80, 24)
		defer vt.Close()
		var raw bytes.Buffer
		done := make(chan error, 1)
		wg.Go(func() {
			var buf [4096]byte
			for {
				n, err := c.Read(buf[:])
				if n > 0 {
					raw.Write(buf[:n])
					_, _ = vt.Write(buf[:n])
					if strings.Contains(vt.String(), "AFTER-APP-MOUSE") {
						done <- nil
						return
					}
				}
				if err != nil {
					done <- err
					return
				}
			}
		})

		select {
		case <-redrawCh:
		case <-time.After(5 * time.Second):
			t.Fatal("legacy catch-up did not request redraw")
		}
		// After recovery, terminalReset must NOT have falsely armed pendingRestore,
		// so a genuine mouse-aware harness enable immediately works while the
		// legacy redraw snapshot itself had no forced wheelMode.
		if err := writePeer([]byte("\r\n\x1b[?1000h\x1b[?1006hAFTER-APP-MOUSE")); err != nil {
			t.Fatal(err)
		}
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		out := raw.Bytes()
		idx := bytes.Index(out, []byte("RECOVERED-LEGACY"))
		if idx < 0 {
			t.Fatalf("missing recovered snapshot: %q", out)
		}
		if hasAnyMouseEnable(out[:idx]) {
			t.Fatalf("legacy catch-up redraw forced mouse enable: %q", out[:idx])
		}
		if !bytes.Contains(out[idx:], []byte("\x1b[?1000h\x1b[?1006h")) {
			t.Fatalf("terminalReset falsely armed pendingRestore and ate genuine app mouse: %q", out[idx:])
		}
	})
}

func TestLegacyAlwaysCaptureRealTmuxDragAndReconnect(t *testing.T) {
	tmuxPath, err := exec.LookPath("tmux")
	if err != nil {
		t.Skip("tmux not installed")
	}

	// Simulate an in-process legacy always-capture supervisor (exact acbe21dded
	// protocol: Viewport:true without Mouse, forced wheelMode on initial paint,
	// redraw, resize, scrollback, and mouse-off/alt-screen transitions).
	const (
		paintMain   = "\x18\x1b[?2026h\x1b[?6l\x1b[r\x1b[?7h\x1b[?1002l\x1b[?1003l\x1b[?1000h\x1b[?1006h\x1b[?1004h\x1b[0m\x1b[2J\x1b[HSTART_TOK LEGACY_READY\x1b[?2026l"
		paintScroll = "\x18\x1b[?2026h\x1b[?6l\x1b[r\x1b[?25l\x1b[0m\x1b[?1000h\x1b[?1006h\x1b[1;1Hhist-01 START_TOK\x1b[K\x1b[0m\x1b[?2026l"
		liveTrigger = "\r\n\x1b[?1000l\x1b[?1049h\x1b[2J\x1b[HSTART_TOK ALT\x1b[?1000h\x1b[?1006h\x1b[?1049l\x1b[2J\x1b[HSTART_TOK AFTER_ALT\x1b[?1000h\x1b[?1006h"
	)

	var connCount int
	var mu sync.Mutex
	id, runID := startMockSupervisorSocket(t, func(conn net.Conn, req request) {
		if req.Op != "tty" {
			return
		}
		mu.Lock()
		connCount++
		mu.Unlock()
		rep := viewerReply{Viewport: req.Viewport} // Mouse intentionally false
		rep.Info.ID, rep.Info.RunID = req.ID, req.RunID
		if writeMessage(conn, rep) != nil {
			return
		}
		if writeFrame(conn, []byte(paintMain)) != nil {
			return
		}
		for {
			var r request
			if readMessage(conn, &r) != nil {
				return
			}
			switch r.Op {
			case "scroll":
				_ = writeFrame(conn, []byte(paintScroll))
			case "live", "redraw", "resize":
				_ = writeFrame(conn, []byte(paintMain))
			case "write":
				if bytes.Contains(r.Data, []byte("T")) {
					_ = writeFrame(conn, []byte(liveTrigger))
				}
			}
			if writeFrame(conn, nil) != nil {
				return
			}
		}
	})

	sockDir, err := os.MkdirTemp("/tmp", "ax-tm-legacy-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(sockDir) })
	sock := filepath.Join(sockDir, "s")
	t.Cleanup(func() { _ = exec.Command(tmuxPath, "-S", sock, "kill-server").Run() })

	cleanEnv := make([]string, 0, len(os.Environ())+5)
	for _, kv := range os.Environ() {
		if strings.HasPrefix(kv, "TMUX=") || strings.HasPrefix(kv, "TMUX_PANE=") {
			continue
		}
		cleanEnv = append(cleanEnv, kv)
	}
	cleanEnv = append(cleanEnv, "TERM=xterm-256color", "LANG=en_US.UTF-8", "LC_ALL=en_US.UTF-8")

	tmuxOut := func(args ...string) string {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), tmuxPath, append([]string{"-S", sock}, args...)...)
		cmd.Env = cleanEnv
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("tmux %v failed: %v (%s)", args, err, out)
		}
		return string(out)
	}

	tmuxOut("-f", "/dev/null", "new-session", "-d", "-x", "100", "-y", "26", "-s", "m", os.Args[0], "__ax_view", id, runID)
	tmuxOut("set-option", "-g", "mouse", "on")
	tmuxOut("set-option", "-g", "focus-events", "on")

	attach := exec.CommandContext(t.Context(), tmuxPath, "-S", sock, "attach-session", "-t", "m")
	attach.Env = cleanEnv
	clientTTY, err := pty.StartWithSize(attach, &pty.Winsize{Cols: 100, Rows: 27})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = clientTTY.Close()
		_ = attach.Process.Kill()
		_ = attach.Wait()
	})
	go io.Copy(io.Discard, clientTTY)

	flags := func() string {
		t.Helper()
		return strings.TrimSpace(tmuxOut("display-message", "-p", "-t", "m:0.0", "#{mouse_any_flag}:#{mouse_sgr_flag}:#{pane_in_mode}"))
	}

	eventually(t, func() bool {
		return strings.TrimSpace(tmuxOut("list-clients")) != "" &&
			strings.Contains(tmuxOut("capture-pane", "-p", "-t", "m:0.0"), "START_TOK LEGACY_READY")
	})

	// 1. Initial attach: mouse flags 0:0:0 and plain drag copies START_TOK.
	if got := flags(); got != "0:0:0" {
		t.Fatalf("legacy attach forced tmux mouse flags: got %q want 0:0:0", got)
	}
	_, _ = clientTTY.WriteString("\x1b[<0;1;1M\x1b[<32;10;1M")
	eventually(t, func() bool { return flags() == "0:0:1" })
	_, _ = clientTTY.WriteString("\x1b[<0;10;1m")
	eventually(t, func() bool {
		return flags() == "0:0:0" && strings.Contains(tmuxOut("show-buffer"), "START_TOK")
	})

	// 2. Live mouse-off + alt-screen transitions keep flags 0:0:0.
	tmuxOut("send-keys", "-t", "m:0.0", "T")
	eventually(t, func() bool {
		return strings.Contains(tmuxOut("capture-pane", "-p", "-t", "m:0.0"), "START_TOK AFTER_ALT")
	})
	if got := flags(); got != "0:0:0" {
		t.Fatalf("legacy mouse-off/alt-screen forced mouse flags: got %q want 0:0:0", got)
	}

	// 3. Scrollback (Shift-PgUp) and return live (Shift-End) keep flags 0:0:0.
	tmuxOut("send-keys", "-t", "m:0.0", "S-PPage")
	eventually(t, func() bool {
		return strings.Contains(tmuxOut("capture-pane", "-p", "-t", "m:0.0"), "hist-01 START_TOK")
	})
	if got := flags(); got != "0:0:0" {
		t.Fatalf("legacy scrollback forced mouse flags: got %q want 0:0:0", got)
	}
	tmuxOut("send-keys", "-t", "m:0.0", "S-End")
	eventually(t, func() bool {
		return strings.Contains(tmuxOut("capture-pane", "-p", "-t", "m:0.0"), "START_TOK LEGACY_READY")
	})
	if got := flags(); got != "0:0:0" {
		t.Fatalf("legacy live return forced mouse flags: got %q want 0:0:0", got)
	}

	// 4. Direct Rex and Tern physical attachments receive no forced ?1000h/?1006h.
	for _, tp := range []string{"rex", "tern"} {
		cmd, tty := launchViewer(t, Info{ID: id, RunID: runID}, "TERM_PROGRAM="+tp, "OSC7577_TOKEN=")
		out := until(t, tty, "START_TOK LEGACY_READY")
		_, _ = tty.Write([]byte{0x1d})
		out += drainViewer(t, cmd, tty, true)
		if hasAnyMouseEnable([]byte(out)) {
			t.Fatalf("legacy %s attachment received forced mouse enable: %q", tp, out)
		}
	}

	mu.Lock()
	gotConns := connCount
	mu.Unlock()
	if gotConns < 3 {
		t.Fatalf("expected >=3 attachments without stopping legacy supervisor, got %d", gotConns)
	}
}
