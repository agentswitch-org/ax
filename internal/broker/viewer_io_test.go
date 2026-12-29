//go:build darwin || linux

package broker

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"charm.land/cvt"
)

// net.Pipe and the virtual clock let the supervisor or terminal stop making
// progress independently without suspending a process or loading the host.
func TestViewerDelayedReceiptAndSlowTerminal(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var wg sync.WaitGroup
		defer wg.Wait()
		local, peer := net.Pipe()
		defer peer.Close()
		c := newViewerClient(t.Context(), local)
		defer c.Close()
		result := make(chan error, 1)
		wg.Go(func() {
			_, err := c.Write([]byte("once\r"))
			if err == nil {
				err = c.Resize(92, 37)
			}
			result <- err
		})
		var req request
		if err := readMessage(peer, &req); err != nil || req.Op != "write" || string(req.Data) != "once\r" {
			t.Fatalf("input: %+v, %v", req, err)
		}
		// The old ACK timer closed the connection here, despite a healthy
		// peer resuming on the same stream. Leave stdout unread as well.
		time.Sleep(6 * time.Second)
		want := bytes.Repeat([]byte("\x1b[6n界\r\n"), 40)
		for i := range want {
			if err := writeFrame(peer, want[i:i+1]); err != nil {
				t.Fatalf("output byte %d: %v", i, err)
			}
		}
		if err := writeFrame(peer, nil); err != nil {
			t.Fatal(err)
		}
		req = request{}
		if err := readMessage(peer, &req); err != nil || req.Op != "resize" || req.Cols != 92 || req.Rows != 37 {
			t.Fatalf("expected next mutation, not a retry: %+v, %v", req, err)
		}
		time.Sleep(6 * time.Second)
		if err := writeFrame(peer, nil); err != nil {
			t.Fatal(err)
		}
		if err := <-result; err != nil {
			t.Fatal(err)
		}
		peer.Close()
		if got, err := io.ReadAll(c); err != nil || !bytes.Equal(got, want) {
			t.Fatalf("terminal stream changed: %q, %v", got, err)
		}
	})
}

func TestViewerMissingReceiptDespiteOutput(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// Wake the producer and interrupt any pipe I/O before joining.
		// Virtual time cannot advance once the bubble's main goroutine exits.
		var wg sync.WaitGroup
		defer wg.Wait()
		local, peer := net.Pipe()
		defer peer.Close()
		c := newViewerClient(t.Context(), local)
		defer c.Close()
		stop := make(chan struct{})
		defer close(stop)
		wg.Go(func() {
			tick := time.NewTicker(time.Second)
			defer tick.Stop()
			for {
				if err := writeFrame(peer, []byte("still rendering")); err != nil {
					return
				}
				select {
				case <-stop:
					return
				case <-tick.C:
				}
			}
		})
		result := make(chan error, 1)
		wg.Go(func() {
			_, err := c.Write([]byte("once"))
			result <- err
		})
		var req request
		if err := readMessage(peer, &req); err != nil || string(req.Data) != "once" {
			t.Fatalf("initial write: %+v, %v", req, err)
		}
		select {
		case err := <-result:
			if !errors.Is(err, os.ErrDeadlineExceeded) {
				t.Fatalf("unconfirmed input: %v", err)
			}
		case <-time.After(16 * time.Second):
			t.Fatal("unrelated output kept an unacknowledged write alive")
		}
		if _, err := readFrame(peer); !errors.Is(err, io.EOF) {
			t.Fatalf("expected disconnect without replay: %v", err)
		}
	})
}

func TestViewerReceiptPassesBurstBetweenFrames(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		server, peer := net.Pipe()
		v := &viewer{conn: server, out: newViewerQueue(), done: make(chan struct{})}
		go v.writeOutput()
		defer func() { <-v.done }()
		defer peer.Close()
		defer v.out.finish()
		v.enqueue([]byte("first"))
		synctest.Wait() // the first frame is blocked on the terminal
		want := bytes.Repeat([]byte("\x1b[?2004h界\x1b[6n"), 40)
		for i := range want {
			v.enqueue(bytes.Clone(want[i : i+1]))
		}
		v.enqueue(nil)
		time.Sleep(6 * time.Second)
		if frame, err := readFrame(peer); err != nil || string(frame) != "first" {
			t.Fatalf("interrupted frame: %q, %v", frame, err)
		}
		if frame, err := readFrame(peer); err != nil || len(frame) != 0 {
			t.Fatalf("receipt behind output: %q, %v", frame, err)
		}
		v.out.finish()
		var got []byte
		for {
			frame, err := readFrame(peer)
			if err == io.EOF {
				break
			}
			if err != nil || len(frame) == 0 {
				t.Fatalf("unexpected frame: %q, %v", frame, err)
			}
			got = append(got, frame...)
		}
		if !bytes.Equal(got, want) {
			t.Fatalf("burst changed: %q", got)
		}
	})
}

func TestViewerStalledSockets(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		server, peer := net.Pipe()
		v := &viewer{conn: server, out: newViewerQueue(), done: make(chan struct{})}
		go v.writeOutput()
		defer func() { <-v.done }()
		defer peer.Close()
		defer v.out.finish()
		v.enqueue([]byte("unread"))
		local, supervisor := net.Pipe()
		defer supervisor.Close()
		c := newViewerClient(t.Context(), local)
		defer c.Close()
		start := time.Now()
		if err := c.Resize(100, 30); !errors.Is(err, os.ErrDeadlineExceeded) || time.Since(start) > 15*time.Second {
			t.Fatalf("stalled request: %v after %v", err, time.Since(start))
		}
		if _, err := readFrame(supervisor); !errors.Is(err, io.EOF) {
			t.Fatalf("expected disconnect without replay after stalled write: %v", err)
		}
		select {
		case <-v.done:
		case <-time.After(time.Second):
			t.Fatal("stalled output still attached")
		}
	})
}

func TestViewerPeerClosedBeforeRequest(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		local, peer := net.Pipe()
		c := newViewerClient(t.Context(), local)
		defer c.Close()
		peer.Close()
		synctest.Wait() // Let the reader report EOF before the write fails.
		if err := c.Resize(100, 30); !errors.Is(err, io.EOF) {
			t.Fatalf("lost peer EOF on resize: %v", err)
		}
	})
}

func TestViewerLargePaintBudget(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		server, peer := net.Pipe()
		defer peer.Close()
		defer server.Close()
		v := &viewer{conn: server, out: newViewerQueue(), done: make(chan struct{})}
		v.enqueue(make([]byte, maxFrame))
		v.enqueue(make([]byte, 1<<20))
		if err := peer.SetReadDeadline(time.Now().Add(time.Second)); err != nil {
			t.Fatal(err)
		}
		if _, err := readFrame(peer); !errors.Is(err, os.ErrDeadlineExceeded) {
			t.Fatalf("disconnected before snapshot and burst fit: %v", err)
		}
		if err := peer.SetReadDeadline(time.Time{}); err != nil {
			t.Fatal(err)
		}
		v.enqueue([]byte("over"))
		if _, err := readFrame(peer); !errors.Is(err, io.EOF) {
			t.Fatalf("oversized backlog not disconnected: %v", err)
		}
	})
}

func TestViewerClientBacklogLimit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		local, peer := net.Pipe()
		defer peer.Close()
		c := newViewerClient(t.Context(), local)
		defer c.Close()
		block := make([]byte, 16<<10)
		// Hold one delivery in flight, then fill the raw queue.
		for range 66 {
			if err := writeFrame(peer, block); err != nil {
				t.Fatal(err)
			}
			synctest.Wait()
		}
		if _, err := readFrame(peer); !errors.Is(err, io.EOF) {
			t.Fatalf("non-reading client still attached: %v", err)
		}
		n, err := io.Copy(io.Discard, c)
		if n != 65*int64(len(block)) || err == nil || !bytes.Contains([]byte(err.Error()), []byte("fell behind")) {
			t.Fatalf("lost queued output or silent truncation: %d, %v", n, err)
		}
	})
}

func TestViewerBacklogIsolatesSlowPeer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		d := newDisplay(80, 24)
		defer d.vt.Close()
		slow, fast := attachGrid(t, d, nil, 80, 24), attachGrid(t, d, nil, 80, 24)
		nextPaint(t, slow)
		nextPaint(t, fast)
		server, peer := net.Pipe()
		defer peer.Close()
		slow.conn = server
		defer server.Close()
		// No writer scheduled for the primary. The secondary must still
		// receive updates even when the raw backlog reaches its hard cap.
		for range 64 {
			slow.enqueue(make([]byte, 16<<10))
		}
		d.output([]byte("live"))
		if !bytes.Contains(nextPaint(t, fast), []byte("live")) {
			t.Fatal("slow primary blocked the other viewer")
		}
		if _, err := readFrame(peer); !errors.Is(err, io.EOF) {
			t.Fatalf("expected disconnect at raw backlog limit: %v", err)
		}
		d.leave(slow, nil)
		nextPaint(t, fast)
		d.output([]byte("\x1b[6n"))
		if got := nextPaint(t, fast); string(got) != "\x1b[6n" {
			t.Fatalf("promoted viewer lost raw device request: %q", got)
		}
	})
}

func TestTerminalClientAbsorbsBurstsAndDeliversAck(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var wg sync.WaitGroup
		defer wg.Wait()
		local, peer := net.Pipe()
		defer peer.Close()
		c := newClient(t.Context(), local, true, true)
		defer c.Close()

		var wantBytes int64
		// 1. Replay a 64-frame burst from an older supervisor.
		legacy := bytes.Repeat([]byte("l"), 7362)
		for range 64 {
			if err := writeFrame(peer, legacy); err != nil {
				t.Fatalf("legacy burst failed: %v", err)
			}
			wantBytes += int64(len(legacy))
		}
		// 2. Darwin-sized 1 KiB burst (2.4 MiB > old 544 KiB raw cliff).
		kib := bytes.Repeat([]byte("a"), 1024)
		for range 2400 {
			if err := writeFrame(peer, kib); err != nil {
				t.Fatalf("1 KiB burst failed: %v", err)
			}
			wantBytes += int64(len(kib))
		}
		// 3. 300 x 15 KiB frames (4.5 MiB > old 64-frame cliff), still within 9 MiB cap.
		paint := bytes.Repeat([]byte("b"), 15<<10)
		for range 300 {
			if err := writeFrame(peer, paint); err != nil {
				t.Fatalf("15 KiB burst failed: %v", err)
			}
			wantBytes += int64(len(paint))
		}
		// 4. Input mutation while ~7.4 MiB is queued must still receive its ACK.
		writeErr := make(chan error, 1)
		wg.Go(func() {
			_, err := c.Write([]byte("\x1b[I"))
			writeErr <- err
		})
		var req request
		if err := readMessage(peer, &req); err != nil || req.Op != "write" || string(req.Data) != "\x1b[I" {
			t.Fatalf("expected focus-in write: %+v, %v", req, err)
		}
		if err := writeFrame(peer, nil); err != nil {
			t.Fatal(err)
		}
		if err := <-writeErr; err != nil {
			t.Fatalf("mid-burst ACK failed: %v", err)
		}

		peer.Close()
		gotBytes, err := io.Copy(io.Discard, c)
		if err != nil {
			t.Fatalf("draining terminal disconnected: %v (read %d)", err, gotBytes)
		}
		if gotBytes != wantBytes {
			t.Fatalf("lost bytes within budget: got %d, want %d", gotBytes, wantBytes)
		}
	})
}

func TestTerminalClientCatchUpResumedMouseAndPartialANSI(t *testing.T) {
	for _, tc := range []struct {
		name           string
		snapshotBefore bool
	}{
		{name: "snapshot-before-ack", snapshotBefore: true},
		{name: "ack-before-snapshot", snapshotBefore: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var wg sync.WaitGroup
				defer wg.Wait()
				local, peer := net.Pipe()
				defer peer.Close()
				c := newClient(t.Context(), local, true, true)
				defer c.Close()

				var reqMu sync.Mutex
				var gotReqs []request
				var sendMu sync.Mutex
				writePeer := func(frame []byte) error {
					sendMu.Lock()
					defer sendMu.Unlock()
					return writeFrame(peer, frame)
				}
				redrawCh := make(chan struct{}, 2)
				wg.Go(func() {
					for {
						var req request
						if err := readMessage(peer, &req); err != nil {
							return
						}
						reqMu.Lock()
						gotReqs = append(gotReqs, req)
						reqMu.Unlock()
						if req.Op == "redraw" {
							// Simulate a supervisor whose writeOutput sends the
							// fresh snapshot either before or after the ACK.
							snap := []byte("\x18\x1b[?2026h\x1b[?6l\x1b[r\x1b[?7h\x1b[?1000h\x1b[?1006h\x1b[0m\x1b[2J\x1b[HRECOVERED-SNAPSHOT\x1b[?2004h\x1b[?2026l")
							if tc.snapshotBefore {
								if err := writePeer(snap); err != nil {
									return
								}
								if err := writePeer(nil); err != nil {
									return
								}
							} else {
								if err := writePeer(nil); err != nil {
									return
								}
								if err := writePeer(snap); err != nil {
									return
								}
							}
							select {
							case redrawCh <- struct{}{}:
							default:
							}
							continue
						}
						if err := writePeer(nil); err != nil {
							return
						}
					}
				})

				// 1. In-flight frame ends in alt-screen + partial ANSI sequence while stdout pauses.
				if err := writePeer([]byte("\x1b[?1049h\x1b[38;2;255")); err != nil {
					t.Fatal(err)
				}
				synctest.Wait()

				// 2. Flood > 10 MiB (> 9 MiB cap) over 3.4s while stdout is completely paused.
				chunk := bytes.Repeat([]byte("X"), 64<<10)
				for i := range 165 {
					if err := writePeer(chunk); err != nil {
						t.Fatalf("flood frame %d failed: %v", i, err)
					}
					if i == 80 {
						time.Sleep(1700 * time.Millisecond)
					}
				}
				time.Sleep(1700 * time.Millisecond)

				// 3. Input mutation DURING the pause (while stale!) must NOT deadlock its ACK.
				if _, err := c.Write([]byte("mid-pause")); err != nil {
					t.Fatalf("mid-pause write deadlocked/failed: %v", err)
				}

				// 4. Resume draining AND concurrently send focus-in + mouse click press/release.
				inputDone := make(chan error, 1)
				wg.Go(func() {
					var in terminalInput
					in.localScroll = true
					in.rows = 24
					_, err := in.feed([]byte("\x1b[I\x1b[<0;100;30M\x1b[<0;100;30m"), c.mutate)
					inputDone <- err
				})

				term := cvt.NewEmulator(80, 24)
				defer term.Close()
				var rawOut bytes.Buffer
				readDone := make(chan error, 1)
				wg.Go(func() {
					var buf [4096]byte
					for {
						n, err := c.Read(buf[:])
						if n > 0 {
							rawOut.Write(buf[:n])
							_, _ = term.Write(buf[:n])
							if strings.Contains(term.String(), "LIVE-AFTER-CATCHUP") {
								readDone <- nil
								return
							}
						}
						if err != nil {
							readDone <- err
							return
						}
					}
				})

				if err := <-inputDone; err != nil {
					t.Fatalf("resumed focus+mouse failed: %v", err)
				}
				select {
				case <-redrawCh:
				case <-time.After(5 * time.Second):
					t.Fatal("client did not request redraw after catch-up")
				}
				if err := writePeer([]byte("\r\nLIVE-AFTER-CATCHUP")); err != nil {
					t.Fatalf("post-recovery live frame failed: %v", err)
				}
				if err := <-readDone; err != nil {
					t.Fatalf("read failed after catch-up: %v", err)
				}

				if term.IsAltScreen() {
					t.Fatal("terminal stayed stuck in alt-screen after catch-up")
				}
				if !strings.Contains(term.String(), "RECOVERED-SNAPSHOT") || !strings.Contains(term.String(), "LIVE-AFTER-CATCHUP") {
					t.Fatalf("terminal did not recover cleanly: %q", term.String())
				}
				if !bytes.Contains(rawOut.Bytes(), []byte(terminalReset)) {
					t.Fatal("missing terminalReset recovery prefix before snapshot")
				}

				// Verify input-once and exact relative ordering of user inputs.
				reqMu.Lock()
				var inputs []string
				redraws := 0
				for _, r := range gotReqs {
					switch r.Op {
					case "redraw":
						redraws++
					default:
						inputs = append(inputs, r.Op+":"+string(r.Data))
					}
				}
				reqMu.Unlock()
				wantInputs := []string{
					"write:mid-pause",
					"write:\x1b[I",
					"mouse:\x1b[<0;100;30M",
					"mouse:\x1b[<0;100;30m",
				}
				if redraws != 1 {
					t.Fatalf("expected exactly 1 redraw, got %d", redraws)
				}
				if strings.Join(inputs, "|") != strings.Join(wantInputs, "|") {
					t.Fatalf("inputs reordered/replayed: got %v, want %v", inputs, wantInputs)
				}
			})
		})
	}
}

func TestTerminalClientCatchUpTimeoutCancelAndEOF(t *testing.T) {
	t.Run("stalled-flood", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			var wg sync.WaitGroup
			defer wg.Wait()
			local, peer := net.Pipe()
			defer peer.Close()
			c := newClient(t.Context(), local, true, true)
			defer c.Close()

			block := make([]byte, 64<<10)
			done := make(chan error, 1)
			wg.Go(func() {
				tick := time.NewTicker(time.Second)
				defer tick.Stop()
				for i := 0; ; i++ {
					if err := writeFrame(peer, block); err != nil {
						done <- err
						return
					}
					if i >= 150 {
						<-tick.C
					}
				}
			})
			synctest.Wait()
			select {
			case err := <-done:
				t.Fatalf("disconnected before viewerTimeout: %v", err)
			default:
			}
			time.Sleep(viewerTimeout + time.Second)
			synctest.Wait()
			if err := <-done; err == nil {
				t.Fatal("stalled terminal under continuous flood stayed attached past viewerTimeout")
			}
			_, err := io.Copy(io.Discard, c)
			if err == nil || !strings.Contains(err.Error(), "fell behind") {
				t.Fatalf("expected fell behind error, got %v", err)
			}
		})
	})

	t.Run("stalled-quiet", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			var wg sync.WaitGroup
			defer wg.Wait()
			local, peer := net.Pipe()
			defer peer.Close()
			c := newClient(t.Context(), local, true, true)
			defer c.Close()

			block := make([]byte, 64<<10)
			// Exceed 9 MiB cap to enter catch-up, then peer goes quiet while stdout stays stuck.
			for range 150 {
				if err := writeFrame(peer, block); err != nil {
					t.Fatalf("initial flood failed: %v", err)
				}
			}
			closed := make(chan error, 1)
			wg.Go(func() {
				_, err := readFrame(peer)
				closed <- err
			})
			synctest.Wait()
			select {
			case err := <-closed:
				t.Fatalf("disconnected before viewerTimeout: %v", err)
			default:
			}
			time.Sleep(viewerTimeout + time.Second)
			synctest.Wait()
			if err := <-closed; !errors.Is(err, io.EOF) {
				t.Fatalf("stalled terminal stayed attached past viewerTimeout: %v", err)
			}
			_, err := io.Copy(io.Discard, c)
			if err == nil || !strings.Contains(err.Error(), "fell behind") {
				t.Fatalf("expected fell behind error, got %v", err)
			}
		})
	})

	t.Run("cancel", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			var wg sync.WaitGroup
			defer wg.Wait()
			local, peer := net.Pipe()
			defer peer.Close()
			c := newClient(t.Context(), local, true, true)

			block := make([]byte, 64<<10)
			for range 150 {
				if err := writeFrame(peer, block); err != nil {
					t.Fatal(err)
				}
			}
			closed := make(chan error, 1)
			wg.Go(func() {
				_, err := readFrame(peer)
				closed <- err
			})
			synctest.Wait()
			start := time.Now()
			_ = c.Close()
			if err := <-closed; !errors.Is(err, io.EOF) {
				t.Fatalf("cancelled client did not close socket: %v", err)
			}
			if time.Since(start) >= time.Second {
				t.Fatalf("cancel waited for timeout: %v", time.Since(start))
			}
		})
	})

	t.Run("clean-eof", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			local, peer := net.Pipe()
			c := newClient(t.Context(), local, true, true)
			defer c.Close()

			block := make([]byte, 64<<10)
			for range 150 {
				if err := writeFrame(peer, block); err != nil {
					t.Fatal(err)
				}
			}
			peer.Close()
			synctest.Wait()
			if _, err := io.Copy(io.Discard, c); err != nil {
				t.Fatalf("clean EOF during catch-up returned error: %v", err)
			}
		})
	})

	t.Run("legacy-no-viewport", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			local, peer := net.Pipe()
			defer peer.Close()
			c := newClient(t.Context(), local, true, false)
			defer c.Close()

			block := make([]byte, 64<<10)
			var err error
			for range 160 {
				if err = writeFrame(peer, block); err != nil {
					break
				}
			}
			if err == nil {
				t.Fatal("legacy non-viewport client did not disconnect at 9 MiB cap")
			}
			_, readErr := io.Copy(io.Discard, c)
			if readErr == nil || !strings.Contains(readErr.Error(), "fell behind") {
				t.Fatalf("expected fell behind on legacy client, got %v", readErr)
			}
		})
	})
}

func TestProjectedViewerDefersPreservesRawAndReconciles(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		d := newDisplay(80, 24)
		defer d.vt.Close()

		// Start v as primary so it receives raw PTY bytes (including partial ANSI).
		server, peer := net.Pipe()
		defer peer.Close()
		v, err := d.join(nil, 1, request{Viewport: true, Cols: 80, Rows: 24}, nil)
		if err != nil {
			t.Fatal(err)
		}
		v.conn = server
		v.writing = true
		go v.writeOutput()
		defer func() {
			d.leave(v, nil)
			<-v.done
		}()

		term := cvt.NewEmulator(80, 24)
		defer term.Close()
		initial, err := readFrame(peer)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = term.Write(initial)

		// Put one frame in flight on the pipe, then queue two raw frames forming a split ANSI sequence.
		d.output([]byte("blocked-first\r\n"))
		synctest.Wait() // writeOutput is now blocked on peer
		d.output([]byte("\x1b[38;2;"))
		d.output([]byte("255;0;0mRAW-INTACT\x1b[0m\r\n"))

		// Join a second physical viewer and activate it so v is demoted to secondary
		// while former-primary raw frames are still queued in v.out.
		other, err := d.join(nil, 2, request{Viewport: true, Cols: 80, Rows: 24}, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer d.leave(other, nil)
		nextPaint(t, other)
		d.Lock()
		err = d.activate(other, nil)
		d.Unlock()
		if err != nil {
			t.Fatal(err)
		}
		nextPaint(t, other)

		// Flood 120 non-sync screen updates, toggle alt-screen + paste mode, and enqueue an ACK.
		for i := range 120 {
			d.output([]byte(fmt.Sprintf("\x1b[2J\x1b[Hframe-%03d\r\n", i)))
			nextPaint(t, other)
		}
		d.output([]byte("\x1b[?1049h\x1b[?2004h\x1b[Hfinal-alt-screen\x1b[24;1Hprompt> ready"))
		nextPaint(t, other)
		v.enqueue(nil)

		// Drain blocked frame, verify ACK jumps ahead, verify BOTH former-primary raw frames
		// were preserved (not erased!), and verify final deferred snapshot converges.
		blocked, err := readFrame(peer)
		if err != nil || !bytes.Contains(blocked, []byte("blocked-first")) {
			t.Fatalf("blocked frame: %q, %v", blocked, err)
		}
		_, _ = term.Write(blocked)
		ack, err := readFrame(peer)
		if err != nil || len(ack) != 0 {
			t.Fatalf("expected ACK ahead of queued output: len=%d, err=%v", len(ack), err)
		}
		var drained [][]byte
		sawRawPart1, sawRawPart2 := false, false
		for !strings.Contains(term.String(), "prompt> ready") {
			f, err := readFrame(peer)
			if err != nil {
				t.Fatalf("readFrame failed before convergence: %v", err)
			}
			drained = append(drained, f)
			if bytes.Contains(f, []byte("\x1b[38;2;")) {
				sawRawPart1 = true
			}
			if bytes.Contains(f, []byte("255;0;0mRAW-INTACT")) {
				sawRawPart2 = true
			}
			_, _ = term.Write(f)
		}
		if !sawRawPart1 || !sawRawPart2 {
			t.Fatalf("former-primary raw frames were erased: part1=%v part2=%v frames=%d", sawRawPart1, sawRawPart2, len(drained))
		}
		if len(drained) > 10 {
			t.Fatalf("expected projected burst to defer instead of sending all 120 frames, got %d frames", len(drained))
		}
		last := drained[len(drained)-1]
		if !term.IsAltScreen() || !bytes.Contains(last, []byte("\x1b[?2004h")) || !strings.Contains(term.String(), "final-alt-screen") {
			t.Fatalf("projected viewer did not converge: alt=%v screen=%q", term.IsAltScreen(), term.String())
		}

		// Scroll history must also survive bursts intact without being erased.
		d.output([]byte("\x1b[?1049l\x1b[2J\x1b[H"))
		nextPaint(t, other)
		for i := range 30 {
			d.output([]byte(fmt.Sprintf("hist-line-%02d\r\n", i)))
			nextPaint(t, other)
		}
		synctest.Wait()
		// Scroll up into history while peer is blocked, then flood live output.
		d.scroll(v, 10)
		for i := range 20 {
			d.output([]byte(fmt.Sprintf("live-ignored-%02d\r\n", i)))
			nextPaint(t, other)
		}
		var sawHistory bool
		for !sawHistory {
			f, err := readFrame(peer)
			if err != nil {
				t.Fatalf("readFrame for history: %v", err)
			}
			_, _ = term.Write(f)
			if strings.Contains(term.String(), "hist-line-00") {
				sawHistory = true
			}
		}
	})
}

func TestProjectedViewerDeferredReconcilesOnFinish(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		d := newDisplay(80, 24)
		defer d.vt.Close()
		primary := attachGrid(t, d, nil, 80, 24)
		nextPaint(t, primary)

		server, peer := net.Pipe()
		defer peer.Close()
		secondary, err := d.join(nil, 1, request{Viewport: true, Cols: 40, Rows: 12}, nil)
		if err != nil {
			t.Fatal(err)
		}
		secondary.conn = server
		secondary.writing = true
		go secondary.writeOutput()

		term := cvt.NewEmulator(40, 12)
		defer term.Close()
		first, err := readFrame(peer)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = term.Write(first)

		// Block writeOutput on one frame, then burst so new deltas are deferred & dirty.
		d.output([]byte("start\r\n"))
		nextPaint(t, primary)
		synctest.Wait()
		for i := range 20 {
			d.output([]byte(fmt.Sprintf("\x1b[2J\x1b[Hmid-%02d\r\n", i)))
			nextPaint(t, primary)
		}
		d.output([]byte("\x1b[2J\x1b[HFINAL-EXIT-OUTPUT"))
		nextPaint(t, primary)

		// Finish display while secondary is still blocked and dirty.
		doneFinish := make(chan struct{})
		go func() {
			d.finish()
			close(doneFinish)
		}()
		synctest.Wait()

		for {
			f, err := readFrame(peer)
			if err == io.EOF {
				break
			}
			if err != nil {
				t.Fatalf("readFrame during finish: %v", err)
			}
			_, _ = term.Write(f)
		}
		<-doneFinish
		<-secondary.done

		if !strings.Contains(term.String(), "FINAL-EXIT-OUTPUT") {
			t.Fatalf("deferred projected viewer lost final output on finish: %q", term.String())
		}
	})
}

func TestProjectedViewerDeferredReconcilesOnPromotion(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		d := newDisplay(80, 24)
		defer d.vt.Close()
		primary, err := d.join(nil, 1, request{Viewport: true, Cols: 80, Rows: 24}, nil)
		if err != nil {
			t.Fatal(err)
		}
		nextPaint(t, primary)

		server, peer := net.Pipe()
		defer peer.Close()
		secondary, err := d.join(nil, 2, request{Viewport: true, Cols: 80, Rows: 24}, nil)
		if err != nil {
			t.Fatal(err)
		}
		secondary.conn = server
		secondary.writing = true
		go secondary.writeOutput()
		defer func() {
			d.leave(secondary, nil)
			<-secondary.done
		}()

		term := cvt.NewEmulator(80, 24)
		defer term.Close()
		first, err := readFrame(peer)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = term.Write(first)

		// Block secondary on one frame, then burst + change alt-screen and native modes.
		d.output([]byte("busy\r\n"))
		nextPaint(t, primary)
		synctest.Wait()
		for i := range 20 {
			d.output([]byte(fmt.Sprintf("\x1b[2J\x1b[Hburst-%02d\r\n", i)))
			nextPaint(t, primary)
		}
		d.output([]byte("\x1b[?1049h\x1b[?2004h\x1b[?1000h\x1b[?1006h\x1b[HPROMOTED-LIVE"))
		nextPaint(t, primary)

		// Promote the deferred dirty secondary to primary by removing primary, then emit a raw device query.
		d.leave(primary, nil)
		d.output([]byte("\x1b[6n"))

		sawModes, sawQuery := false, false
		for !sawQuery {
			f, err := readFrame(peer)
			if err != nil {
				t.Fatalf("readFrame after promotion: %v", err)
			}
			if bytes.Contains(f, []byte("\x1b[?2004h")) && bytes.Contains(f, []byte("\x1b[?1000h")) && bytes.Contains(f, []byte("\x1b[?1006h")) {
				sawModes = true
			}
			if string(f) == "\x1b[6n" {
				sawQuery = true
				continue
			}
			_, _ = term.Write(f)
		}
		if !sawModes || !term.IsAltScreen() || !strings.Contains(term.String(), "PROMOTED-LIVE") {
			t.Fatalf("promoted viewer did not reconcile: modes=%v alt=%v screen=%q", sawModes, term.IsAltScreen(), term.String())
		}
	})
}

func TestWebRelayViewerUnaffectedByProjectedDeferral(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		currentID := "sess-a"
		d := newDisplay(80, 24)
		defer d.vt.Close()
		primary, err := d.join(nil, 1, request{Viewport: true, Cols: 80, Rows: 24}, nil)
		if err != nil {
			t.Fatal(err)
		}
		nextPaint(t, primary)
		d.outputID = func() string { return currentID }

		server, peer := net.Pipe()
		defer peer.Close()
		web, err := d.join(nil, 0, request{ID: "sess-a", Cols: 40, Rows: 12}, nil)
		if err != nil {
			t.Fatal(err)
		}
		web.conn = server
		web.writing = true
		go web.writeOutput()
		defer func() {
			d.leave(web, nil)
			<-web.done
		}()

		if web.canDeferProjected() {
			t.Fatal("ID-bound Web/relay viewer must never use physical projected deferral")
		}
		if _, err := readFrame(peer); err != nil {
			t.Fatal(err)
		}
		// Queue 6 frames while peer is blocked — none should be deferred into dirty state.
		d.output([]byte("w0\r\n"))
		nextPaint(t, primary)
		synctest.Wait()
		for i := 1; i <= 5; i++ {
			d.output([]byte(fmt.Sprintf("w%d\r\n", i)))
			nextPaint(t, primary)
		}
		if web.syncModes || web.out.dirty {
			t.Fatalf("Web/relay viewer entered deferred state: syncModes=%v dirty=%v", web.syncModes, web.out.dirty)
		}
		// Revoke ID: next output must close the Web/relay viewer immediately.
		currentID = "sess-b"
		d.output([]byte("secret-for-b\r\n"))
		nextPaint(t, primary)
		for {
			f, err := readFrame(peer)
			if err != nil {
				break
			}
			if bytes.Contains(f, []byte("secret-for-b")) {
				t.Fatal("revoked Web/relay viewer received output for switched ID")
			}
		}
	})
}
