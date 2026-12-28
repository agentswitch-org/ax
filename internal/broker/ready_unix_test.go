//go:build darwin || linux

package broker

import (
	"bytes"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/axdir"
	"github.com/agentswitch-org/ax/internal/live"
	"github.com/creack/pty"
	"golang.org/x/sys/unix"
	"golang.org/x/term"
)

func runReadyHarness(args []string) int {
	if len(args) < 2 {
		return 2
	}
	mode, logPath := args[0], args[1]
	switch mode {
	case "cooked":
		fmt.Print("cooked-ready\r\n")
	case "raw-nobp":
		if _, err := term.MakeRaw(0); err != nil {
			return 1
		}
		fmt.Print("raw-ready")
	case "raw-bp":
		if _, err := term.MakeRaw(0); err != nil {
			return 1
		}
		fmt.Print("\x1b[?2004hREADY")
	case "raw-bp-feed":
		if _, err := term.MakeRaw(0); err != nil {
			return 1
		}
		publishTestFeed(os.Getenv("AX_AGENT_FEED_SOCKET"), os.Getenv("AX_MANAGED_RUN_ID"), args[2], 1, "working")
		fmt.Print("\x1b[?2004hREADY")
	default:
		return 2
	}
	f, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0600)
	if err != nil {
		return 1
	}
	defer f.Close()
	var buf [4096]byte
	for {
		n, err := os.Stdin.Read(buf[:])
		if n > 0 {
			chunk := buf[:n]
			_, _ = f.WriteString(hex.EncodeToString(chunk) + "\n")
			_ = f.Sync()
			if mode == "raw-bp-feed" && bytes.Contains(chunk, []byte("IDLE_NOW")) {
				publishTestFeed(os.Getenv("AX_AGENT_FEED_SOCKET"), os.Getenv("AX_MANAGED_RUN_ID"), args[2], 2, "idle")
			}
			fmt.Printf("GOT:%d\r\n", n)
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				return 0
			}
			return 1
		}
	}
}

func publishTestFeed(sock, runID, sessionID string, seq int64, phase string) {
	if sock == "" || runID == "" || sessionID == "" {
		return
	}
	c, err := net.DialTimeout("unix", sock, time.Second)
	if err != nil {
		return
	}
	defer c.Close()
	e := &AgentEvent{
		Source: os.Getenv("AX_AGENT_FEED_SOURCE"),
		Seq:    seq,
		At:     time.Now().UnixMilli(),
		Phase:  phase,
	}
	_ = c.SetDeadline(time.Now().Add(time.Second))
	if writeMessage(c, request{Op: "publish", ID: sessionID, RunID: runID, Event: e}) == nil {
		// Wait for the supervisor to accept, verify LOCAL_PEERPID, and close.
		_, _ = io.Copy(io.Discard, c)
	}
}

func readCapturedHex(t *testing.T, path string) []byte {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		t.Fatal(err)
	}
	var out bytes.Buffer
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		if line == "" {
			continue
		}
		b, err := hex.DecodeString(line)
		if err != nil {
			t.Fatal(err)
		}
		out.Write(b)
	}
	return out.Bytes()
}

func TestTerminalProtocolReplyFilter(t *testing.T) {
	allowed := [][]byte{
		[]byte("\x1b[I"),
		[]byte("\x1b[O"),
		[]byte("\x1b[I\x1b[O"),
		[]byte("\x1b[?62;1;2;6;22c"),
		[]byte("\x1b[>1;10;0c"),
		[]byte("\x1b[24;1R"),
		[]byte("\x1b[?1;1R"),
		[]byte("\x1b[0n"),
		[]byte("\x1b[?0n"),
		[]byte("\x1b[?2004;1$y"),
		[]byte("\x1b[?0u"),
		[]byte("\x1b[4;600;800t"),
		[]byte("\x1b]10;rgb:ffff/ffff/ffff\x07"),
		[]byte("\x1b]11;rgb:0000/0000/0000\x1b\\"),
		[]byte("\x1b]4;0;rgb:0000/0000/0000\x1b\\"),
		[]byte("\x1bP>|ghostty 1.0\x1b\\"),
		[]byte("\x1bP1$r0m\x1b\\"),
	}
	for _, in := range allowed {
		if !isTerminalProtocolReply(in) {
			t.Errorf("expected terminal protocol reply to be ignored: %q", in)
		}
	}

	rejected := [][]byte{
		nil,
		[]byte("a"),
		[]byte("\r"),
		[]byte("\x03"),
		[]byte("\x1b"),
		[]byte("\x1b[A"),
		[]byte("\x1b[13u"),
		[]byte("\x1b[13;2u"),
		[]byte("\x1b[97u"),
		[]byte("\x1b[200~hi\x1b[201~"),
		[]byte("\x1b[<0;10;5M"),
		[]byte("\x1b[Ia"),
		[]byte("a\x1b[I"),
		[]byte("\x1b[1;2;3R"),
		[]byte("\x1b[?c"),
		[]byte("\x1b]10;bad\n\x07"),
	}
	for _, in := range rejected {
		if isTerminalProtocolReply(in) {
			t.Errorf("expected user input not to be treated as protocol reply: %q", in)
		}
	}
}

func startReadyHarness(t *testing.T, mode, format string) (Info, string) {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	spec := isolate(t)
	logPath := filepath.Join(t.TempDir(), "input.hex")
	spec.Format = format
	spec.Argv = []string{exe, "ready-harness", mode, logPath, spec.ID}
	return start(t, spec), logPath
}

func TestOMPStopRejectsConcurrentInputDraftAndSwitch(t *testing.T) {
	i, _ := startReadyHarness(t, "raw-bp", "omp")
	if err := live.StartOMP(i.ID, i.PID); err != nil {
		t.Fatal(err)
	}
	report := func(id string) {
		t.Helper()
		if err := axdir.WriteFileAtomic(routePath(i.PID), []byte(i.ID+"\t"+id), 0600); err != nil {
			t.Fatal(err)
		}
	}
	report(i.ID)
	until(t, open(t, i), "READY")
	ctx := t.Context()
	if err := Send(ctx, i.ID, i.RunID, "draft", false, false); err != nil {
		t.Fatal(err)
	}
	if err := StopOMPReady(ctx, i, 1); err == nil || !strings.Contains(err.Error(), "draft") {
		t.Fatalf("draft lost: %v", err)
	}
	if err := Send(ctx, i.ID, i.RunID, "", true, false); err != nil {
		t.Fatal(err)
	}
	if err := StopOMPReady(ctx, i, 1); err == nil {
		t.Fatal("concurrent submit ignored")
	}
	report("20000000-0000-4000-8000-000000000002")
	if err := StopOMPReady(ctx, i, 2); err == nil {
		t.Fatal("stopped a switched conversation")
	}
	report(i.ID)
	if err := StopOMPReady(ctx, i, 2); err != nil {
		t.Fatalf("lost idle original owner: %v", err)
	}
}

func TestReadinessRejectsWrongRunAtStartup(t *testing.T) {
	info, _ := startReadyHarness(t, "cooked", "")
	dir, err := runtimeDir(false)
	if err != nil {
		t.Fatal(err)
	}
	// Reach the new supervisor itself, not a missing socket for the old run.
	c, err := net.Dial("unix", filepath.Join(dir, info.RunID+".sock"))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(2 * time.Second))
	if err := writeMessage(c, request{Op: "ready", ID: info.ID, RunID: strings.Repeat("f", 32)}); err != nil {
		t.Fatal(err)
	}
	var r reply
	if err := readMessage(c, &r); err != nil || r.Error != errStale.Error() || r.Ready != nil {
		t.Fatalf("wrong generation: %+v, err=%v", r, err)
	}
	if st, err := Readiness(t.Context(), info.ID, info.RunID); err != nil || st.Info.PID != info.PID {
		t.Fatalf("current generation: %+v, err=%v", st, err)
	}
}

func TestReadinessRefusesUnreadyPTY(t *testing.T) {
	t.Run("cooked PTY", func(t *testing.T) {
		info, logPath := startReadyHarness(t, "cooked", "")
		eventually(t, func() bool {
			st, err := Readiness(t.Context(), info.ID, info.RunID)
			return err == nil && st.HasOutput
		})
		st, err := Readiness(t.Context(), info.ID, info.RunID)
		if err != nil {
			t.Fatal(err)
		}
		if st.RawMode || st.BracketedPaste || st.PTYReady() {
			t.Fatalf("cooked PTY reported ready: %+v", st)
		}
		if _, err := SendReady(t.Context(), info.ID, info.RunID, "hello", st.InputSeq); !errors.Is(err, ErrNotReady) {
			t.Fatalf("SendReady on cooked PTY = %v, want ErrNotReady", err)
		}
		if got := readCapturedHex(t, logPath); len(got) != 0 {
			t.Fatalf("cooked PTY received bytes despite refusal: %q", got)
		}
	})

	t.Run("raw without bracketed paste", func(t *testing.T) {
		info, logPath := startReadyHarness(t, "raw-nobp", "")
		eventually(t, func() bool {
			st, err := Readiness(t.Context(), info.ID, info.RunID)
			return err == nil && st.RawMode && st.HasOutput
		})
		st, err := Readiness(t.Context(), info.ID, info.RunID)
		if err != nil {
			t.Fatal(err)
		}
		if !st.RawMode || !st.ForegroundOK || st.BracketedPaste || st.PTYReady() {
			t.Fatalf("unexpected readiness without bracketed paste: %+v", st)
		}
		if _, err := SendReady(t.Context(), info.ID, info.RunID, "hello", st.InputSeq); !errors.Is(err, ErrNotReady) {
			t.Fatalf("SendReady without bracketed paste = %v, want ErrNotReady", err)
		}
		if got := readCapturedHex(t, logPath); len(got) != 0 {
			t.Fatalf("unready PTY received bytes despite refusal: %q", got)
		}
	})
}

func TestReadinessDraftConcurrentInputAndInterrupt(t *testing.T) {
	info, logPath := startReadyHarness(t, "raw-bp", "")
	eventually(t, func() bool {
		st, err := Readiness(t.Context(), info.ID, info.RunID)
		return err == nil && st.PTYReady()
	})
	st, err := Readiness(t.Context(), info.ID, info.RunID)
	if err != nil {
		t.Fatal(err)
	}
	if !st.PTYReady() || st.UnsubmittedDraft || st.InputSeq != 0 {
		t.Fatalf("unexpected initial ready state: %+v", st)
	}

	// Viewer protocol replies must not dirty drafts or advance InputSeq.
	v := open(t, info)
	until(t, v, "READY")
	for _, reply := range [][]byte{
		[]byte("\x1b[I"),
		[]byte("\x1b[O"),
		[]byte("\x1b[?62;1c"),
		[]byte("\x1b[24;1R"),
		[]byte("\x1b[?0u"),
		[]byte("\x1b]10;rgb:ffff/ffff/ffff\x07"),
	} {
		if _, err := v.Write(reply); err != nil {
			t.Fatal(err)
		}
	}
	st, err = Readiness(t.Context(), info.ID, info.RunID)
	if err != nil {
		t.Fatal(err)
	}
	if st.UnsubmittedDraft || st.InputSeq != 0 {
		t.Fatalf("terminal protocol replies dirtied readiness: %+v", st)
	}

	// Guarded send succeeds and wraps text in bracketed paste + Enter.
	seq1, err := SendReady(t.Context(), info.ID, info.RunID, "hello", st.InputSeq)
	if err != nil {
		t.Fatalf("SendReady: %v", err)
	}
	if seq1 != 1 {
		t.Fatalf("InputSeq = %d, want 1", seq1)
	}
	eventually(t, func() bool {
		return bytes.Contains(readCapturedHex(t, logPath), []byte("\x1b[200~hello\x1b[201~\r"))
	})

	// Stale InputSeq refuses SendReady and InterruptReady before writing.
	if _, err := SendReady(t.Context(), info.ID, info.RunID, "stale", 0); !errors.Is(err, ErrNotReady) {
		t.Fatalf("stale SendReady = %v, want ErrNotReady", err)
	}
	if _, err := InterruptReady(t.Context(), info.ID, info.RunID, 0); !errors.Is(err, ErrNotReady) {
		t.Fatalf("stale InterruptReady = %v, want ErrNotReady", err)
	}
	if bytes.Contains(readCapturedHex(t, logPath), []byte("stale")) || bytes.Contains(readCapturedHex(t, logPath), []byte{3}) {
		t.Fatalf("stale guarded ops wrote to PTY: %q", readCapturedHex(t, logPath))
	}

	// Guarded interrupt with exact InputSeq writes Ctrl-C and advances InputSeq.
	seq2, err := InterruptReady(t.Context(), info.ID, info.RunID, seq1)
	if err != nil {
		t.Fatalf("InterruptReady: %v", err)
	}
	if seq2 != seq1+1 {
		t.Fatalf("interrupt InputSeq = %d, want %d", seq2, seq1+1)
	}
	eventually(t, func() bool {
		return bytes.Contains(readCapturedHex(t, logPath), []byte{3})
	})

	// Staged draft via Send(Enter:false) blocks SendReady.
	if err := Send(t.Context(), info.ID, info.RunID, "draft", false, false); err != nil {
		t.Fatal(err)
	}
	st, err = Readiness(t.Context(), info.ID, info.RunID)
	if err != nil {
		t.Fatal(err)
	}
	if !st.UnsubmittedDraft || st.InputSeq <= seq2 {
		t.Fatalf("staged draft not tracked: %+v", st)
	}
	if _, err := SendReady(t.Context(), info.ID, info.RunID, "blocked", st.InputSeq); !errors.Is(err, ErrNotReady) {
		t.Fatalf("SendReady with staged draft = %v, want ErrNotReady", err)
	}

	// Plain Enter from viewer submits draft; line continuation and paste stay unsubmitted.
	if _, err := v.Write([]byte("\r")); err != nil {
		t.Fatal(err)
	}
	st, err = Readiness(t.Context(), info.ID, info.RunID)
	if err != nil {
		t.Fatal(err)
	}
	if st.UnsubmittedDraft {
		t.Fatalf("plain Enter did not clear UnsubmittedDraft: %+v", st)
	}

	for _, draftCase := range []struct {
		name  string
		write []byte
	}{
		{"typing", []byte("partial")},
		{"backslash-enter", []byte("\\\r")},
		{"alt-enter", []byte("\x1b\r")},
		{"bracketed-paste-with-cr", []byte("\x1b[200~line1\rline2\x1b[201~")},
	} {
		if _, err := v.Write(draftCase.write); err != nil {
			t.Fatal(err)
		}
		st, err = Readiness(t.Context(), info.ID, info.RunID)
		if err != nil {
			t.Fatal(err)
		}
		if !st.UnsubmittedDraft {
			t.Fatalf("%s did not set UnsubmittedDraft: %+v", draftCase.name, st)
		}
		if _, err := SendReady(t.Context(), info.ID, info.RunID, "blocked-"+draftCase.name, st.InputSeq); !errors.Is(err, ErrNotReady) {
			t.Fatalf("SendReady after %s = %v, want ErrNotReady", draftCase.name, err)
		}
		if _, err := v.Write([]byte("\r")); err != nil {
			t.Fatal(err)
		}
	}
}

func TestReadinessLiveFeedPhaseBlocksBusy(t *testing.T) {
	info, logPath := startReadyHarness(t, "raw-bp-feed", "pi")
	eventually(t, func() bool {
		st, err := Readiness(t.Context(), info.ID, info.RunID)
		return err == nil && st.PTYReady() && st.FeedPhase == "working"
	})
	st, err := Readiness(t.Context(), info.ID, info.RunID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := SendReady(t.Context(), info.ID, info.RunID, "while-working", st.InputSeq); !errors.Is(err, ErrNotReady) {
		t.Fatalf("SendReady while feed working = %v, want ErrNotReady", err)
	}
	if bytes.Contains(readCapturedHex(t, logPath), []byte("while-working")) {
		t.Fatalf("busy feed allowed write to PTY")
	}

	// Tell the fake harness to publish "idle", then guarded send succeeds.
	if err := Send(t.Context(), info.ID, info.RunID, "IDLE_NOW", true, false); err != nil {
		t.Fatal(err)
	}
	eventually(t, func() bool {
		st, err := Readiness(t.Context(), info.ID, info.RunID)
		return err == nil && st.FeedPhase == "idle" && !st.UnsubmittedDraft
	})
	st, err = Readiness(t.Context(), info.ID, info.RunID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := SendReady(t.Context(), info.ID, info.RunID, "after-idle", st.InputSeq); err != nil {
		t.Fatalf("SendReady after feed idle = %v", err)
	}
	eventually(t, func() bool {
		return bytes.Contains(readCapturedHex(t, logPath), []byte("after-idle"))
	})
}

func deterministicPartitions(data []byte) [][][]byte {
	var out [][][]byte
	// 1. Whole chunk
	out = append(out, [][]byte{data})
	// 2. Single-byte chunks
	singles := make([][]byte, len(data))
	for i := range data {
		singles[i] = data[i : i+1]
	}
	out = append(out, singles)
	// 3. Every 2-way split
	for i := 1; i < len(data); i++ {
		out = append(out, [][]byte{data[:i], data[i:]})
	}
	// 4. Deterministic multi-chunk splits with varying strides (2, 3, 4, alternating)
	for _, sizes := range [][]int{{2, 3, 1, 4}, {3, 1, 2, 5}, {4, 2, 1, 1, 3}, {1, 4, 2, 2}} {
		var parts [][]byte
		for pos, k := 0, 0; pos < len(data); k++ {
			step := sizes[k%len(sizes)]
			end := min(len(data), pos+step)
			parts = append(parts, data[pos:end])
			pos = end
		}
		out = append(out, parts)
	}
	return out
}

func TestNoteViewerWriteIncrementalFramingArbitrarySplits(t *testing.T) {
	t.Run("exact split paste start ESC[20 then 0~draft CR never clears before END", func(t *testing.T) {
		var s supervisor
		s.noteViewerWrite([]byte("\x1b[20"))
		if !s.viewer.hasDraft() {
			t.Fatal("partial paste start must stay fail-closed")
		}
		s.noteViewerWrite([]byte("0~draft\r"))
		if !s.viewer.inPaste || !s.viewer.hasDraft() || s.inputSeq == 0 {
			t.Fatalf("embedded CR inside split paste cleared draft: inPaste=%v draft=%v seq=%d", s.viewer.inPaste, s.viewer.hasDraft(), s.inputSeq)
		}
		s.noteViewerWrite([]byte("more\r\x1b[20"))
		if !s.viewer.inPaste || !s.viewer.hasDraft() {
			t.Fatalf("split paste end cleared draft prematurely: inPaste=%v draft=%v", s.viewer.inPaste, s.viewer.hasDraft())
		}
		s.noteViewerWrite([]byte("1~"))
		if s.viewer.inPaste || !s.viewer.hasDraft() {
			t.Fatalf("paste end state wrong: inPaste=%v draft=%v", s.viewer.inPaste, s.viewer.hasDraft())
		}
		s.noteViewerWrite([]byte("\r"))
		if s.viewer.hasDraft() {
			t.Fatal("plain CR after paste end did not clear draft")
		}
	})

	t.Run("arbitrary splits of bracketed paste with embedded CR", func(t *testing.T) {
		payloads := [][]byte{
			[]byte("\x1b[200~draft\rline2\r\x1b[201~"),
			[]byte("\x1b[200~foo\x1b[20\x1b[201~"),
			[]byte("\x1b[200~foo\x1b[201x\r\x1b[201~"),
			[]byte("\x1b[20\x1b[200~draft\r\x1b[201~"),
			[]byte("\x1b]10;abc\x1b[200~draft\r\x1b[201~"),
			[]byte("\x1b\x1b[200~draft\r\x1b[201~"),
		}
		for _, payload := range payloads {
			for pIdx, parts := range deterministicPartitions(payload) {
				var s supervisor
				for i, chunk := range parts {
					s.noteViewerWrite(chunk)
					if !s.viewer.hasDraft() {
						t.Fatalf("payload=%q partition=%d step=%d (%q): draft cleared before paste end", payload, pIdx, i, chunk)
					}
				}
				if s.viewer.inPaste || !s.viewer.hasDraft() || s.inputSeq == 0 {
					t.Fatalf("payload=%q partition=%d: final state inPaste=%v draft=%v seq=%d", payload, pIdx, s.viewer.inPaste, s.viewer.hasDraft(), s.inputSeq)
				}
				// Plain CR after completed paste submits and clears draft.
				s.noteViewerWrite([]byte("\r"))
				if s.viewer.hasDraft() {
					t.Fatalf("payload=%q partition=%d: plain CR after paste end left draft set", payload, pIdx)
				}
			}
		}
	})

	t.Run("arbitrary splits of paste ending with backslash or esc keep draft on CR", func(t *testing.T) {
		for _, payload := range [][]byte{
			[]byte("\x1b[200~line\\\x1b[201~"),
			[]byte("\x1b[200~line\x1b\x1b[201~"),
		} {
			for pIdx, parts := range deterministicPartitions(payload) {
				var s supervisor
				for _, chunk := range parts {
					s.noteViewerWrite(chunk)
				}
				s.noteViewerWrite([]byte("\r"))
				if !s.viewer.hasDraft() {
					t.Fatalf("payload=%q partition=%d: CR after trailing backslash/esc paste cleared draft", payload, pIdx)
				}
				s.noteViewerWrite([]byte("\r"))
				if s.viewer.hasDraft() {
					t.Fatalf("payload=%q partition=%d: subsequent plain CR did not clear draft", payload, pIdx)
				}
			}
		}
	})

	t.Run("arbitrary splits of terminal protocol replies never dirty draft or inputSeq", func(t *testing.T) {
		replies := [][]byte{
			[]byte("\x1b[I\x1b[O"),
			[]byte("\x1b[?62;1;2;6;22c"),
			[]byte("\x1b[>1;10;0c"),
			[]byte("\x1b[24;1R"),
			[]byte("\x1b[?2004;1$y"),
			[]byte("\x1b[?0u"),
			[]byte("\x1b[4;600;800t"),
			[]byte("\x1b]10;rgb:ffff/ffff/ffff\x07"),
			[]byte("\x1b]11;rgb:0000/0000/0000\x1b\\"),
			[]byte("\x1bP>|ghostty 1.0\x1b\\"),
		}
		for _, reply := range replies {
			for pIdx, parts := range deterministicPartitions(reply) {
				var s supervisor
				for _, chunk := range parts {
					s.noteViewerWrite(chunk)
				}
				if s.viewer.hasDraft() || s.inputSeq != 0 || !s.lastInputAt.IsZero() {
					t.Fatalf("reply=%q partition=%d dirtied state: draft=%v seq=%d last=%v", reply, pIdx, s.viewer.hasDraft(), s.inputSeq, s.lastInputAt)
				}
			}
		}
	})

	t.Run("mixed protocol replies plain CR and escaped CR across arbitrary splits", func(t *testing.T) {
		for pIdx, parts := range deterministicPartitions([]byte("draft\x1b[I\r")) {
			var s supervisor
			for _, chunk := range parts {
				s.noteViewerWrite(chunk)
			}
			if s.viewer.hasDraft() || s.inputSeq == 0 {
				t.Fatalf("draft+focus+CR partition=%d: draft=%v seq=%d", pIdx, s.viewer.hasDraft(), s.inputSeq)
			}
		}
		for pIdx, parts := range deterministicPartitions([]byte("draft\\\x1b[I\r")) {
			var s supervisor
			for _, chunk := range parts {
				s.noteViewerWrite(chunk)
			}
			if !s.viewer.hasDraft() || s.inputSeq == 0 {
				t.Fatalf("backslash+focus+CR partition=%d cleared draft", pIdx)
			}
		}
		for pIdx, parts := range deterministicPartitions([]byte("\x1b\r")) {
			var s supervisor
			for _, chunk := range parts {
				s.noteViewerWrite(chunk)
			}
			if !s.viewer.hasDraft() || s.inputSeq == 0 {
				t.Fatalf("alt+enter partition=%d cleared draft", pIdx)
			}
		}
		// Unterminated oversized OSC stays bounded and marks user draft.
		var s supervisor
		s.noteViewerWrite(append([]byte("\x1b]10;"), bytes.Repeat([]byte("a"), maxEscBuf+64)...))
		if len(s.viewer.escBuf) > maxEscBuf || !s.viewer.hasDraft() || s.inputSeq == 0 {
			t.Fatalf("oversized escape buffer state: len=%d draft=%v seq=%d", len(s.viewer.escBuf), s.viewer.hasDraft(), s.inputSeq)
		}
	})
}

func TestReadinessEncodedEnterDraftAndSubmit(t *testing.T) {
	for _, tc := range []struct {
		name, input string
		submits     bool
	}{
		{"Kitty", "\x1b[13u", true},
		{"Kitty explicit press", "\x1b[13;1:1u", true},
		{"Kitty keypad", "\x1b[57414;1u", true},
		{"modifyOtherKeys", "\x1b[27;1;13~", true},
		{"Shift", "\x1b[13;2u", false},
		{"Alt", "\x1b[13;3u", false},
		{"Ctrl", "\x1b[13;5u", false},
		{"modified keypad", "\x1b[57414;2u", false},
		{"modified modifyOtherKeys", "\x1b[27;3;13~", false},
		{"release", "\x1b[13;1:3u", false},
		{"malformed event", "\x1b[13;1:4u", false},
		{"other key", "\x1b[97u", false},
		{"reply", "\x1b[?13u", false},
		{"escaped CR", "\\\r", false},
		{"Alt CR", "\x1b\r", false},
		{"escaped Kitty", "\\\x1b[13u", false},
		{"escaped modifyOtherKeys", "\\\x1b[27;1;13~", false},
		{"escaped across Shift", "\\\x1b[57441;2u\x1b[57441;1:3u\x1b[13u", false},
		{"escaped across Ctrl", "\\\x1b[57442;5:1u\x1b[57442;1:3u\r", false},
		{"escaped across empty paste", "\\\x1b[200~\x1b[201~\x1b[13u", false},
		{"escaped CR across empty paste", "\\\x1b[200~\x1b[201~\r", false},
		{"pasted escape across empty paste", "\x1b[200~\\\x1b[201~\x1b[200~\x1b[201~\x1b[27;1;13~", false},
		{"Kitty backslash", "\x1b[92u\x1b[13u", false},
		{"Kitty Escape", "\x1b[27u\x1b[27;1;13~", false},
		{"paste", "\x1b[200~\x1b[13u\x1b[27;1;13~\r\x1b[201~", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, parts := range deterministicPartitions([]byte(tc.input)) {
				var s supervisor
				s.noteViewerWrite([]byte("draft"))
				s.submitOrigin.feedPhysicalUser("tty", []byte("draft"), false)
				before := s.inputSeq
				for i, part := range parts {
					s.noteViewerWrite(part)
					got := s.submitOrigin.feedPhysicalUser("tty", part, false)
					want := tc.submits && i == len(parts)-1
					if got != want || s.viewer.hasDraft() == want {
						t.Fatalf("parts=%q step=%d: submit=%v draft=%v, want submit=%v", parts, i, got, s.viewer.hasDraft(), want)
					}
				}
				if tc.submits && (s.inputSeq != before+1 || s.viewer.pendingSequence()) {
					t.Fatalf("parts=%q: seq=%d pending=%v", parts, s.inputSeq, s.viewer.pendingSequence())
				}
			}
		})
	}
}

func TestReadinessNonViewportEscapedEnter(t *testing.T) {
	info, _ := startReadyHarness(t, "raw-bp", "")
	v := open(t, info)
	until(t, v, "READY")
	for _, middle := range []string{"\x1b[57441;2u\x1b[57441;1:3u", "\x1b[200~\x1b[201~"} {
		for _, enter := range []string{"\x1b[13u", "\r"} {
			for _, chunk := range []string{"draft\\", middle, enter} {
				if _, err := v.Write([]byte(chunk)); err != nil {
					t.Fatal(err)
				}
			}
			st, err := Readiness(t.Context(), info.ID, info.RunID)
			if err != nil || !st.UnsubmittedDraft {
				t.Fatalf("escaped %q after %q cleared draft: %+v %v", enter, middle, st, err)
			}
			if _, err := SendReady(t.Context(), info.ID, info.RunID, "blocked", st.InputSeq); !errors.Is(err, ErrNotReady) {
				t.Fatalf("guarded send after escaped Enter: %v", err)
			}
			if _, err := v.Write([]byte(enter)); err != nil {
				t.Fatal(err)
			}
			if st, err := Readiness(t.Context(), info.ID, info.RunID); err != nil || st.UnsubmittedDraft {
				t.Fatalf("second %q did not submit: %+v %v", enter, st, err)
			}
		}
	}
}

func TestReadinessEncodedEnterOverViewer(t *testing.T) {
	info, logPath := startReadyHarness(t, "raw-bp", "")
	v := open(t, info)
	until(t, v, "READY")
	for _, key := range []string{"\x1b[13u", "\x1b[27;1;13~"} {
		if _, err := v.Write([]byte("draft" + key[:len(key)-1])); err != nil {
			t.Fatal(err)
		}
		before, err := Readiness(t.Context(), info.ID, info.RunID)
		if err != nil || !before.UnsubmittedDraft {
			t.Fatalf("incomplete %q did not block: %+v %v", key, before, err)
		}
		if _, err := SendReady(t.Context(), info.ID, info.RunID, "blocked", before.InputSeq); !errors.Is(err, ErrNotReady) {
			t.Fatalf("guarded send before %q completed: %v", key, err)
		}
		if _, err := v.Write([]byte(key[len(key)-1:])); err != nil {
			t.Fatal(err)
		}
		after, err := Readiness(t.Context(), info.ID, info.RunID)
		if err != nil || after.UnsubmittedDraft || after.InputSeq != before.InputSeq+1 {
			t.Fatalf("completed %q: %+v %v", key, after, err)
		}
		if _, err := SendReady(t.Context(), info.ID, info.RunID, "after", after.InputSeq); err != nil {
			t.Fatalf("guarded send after %q: %v", key, err)
		}
		eventually(t, func() bool {
			return bytes.Contains(readCapturedHex(t, logPath), []byte("draft"+key+"\x1b[200~after\x1b[201~\r"))
		})
	}
}

func TestReadinessSplitPasteAndRepliesOverRealViewer(t *testing.T) {
	info, logPath := startReadyHarness(t, "raw-bp", "")
	eventually(t, func() bool {
		st, err := Readiness(t.Context(), info.ID, info.RunID)
		return err == nil && st.PTYReady()
	})
	v := open(t, info)
	until(t, v, "READY")

	// Split terminal reply across two writes: fail-closed mid-sequence, clean once complete.
	if _, err := v.Write([]byte("\x1b[24;")); err != nil {
		t.Fatal(err)
	}
	st, err := Readiness(t.Context(), info.ID, info.RunID)
	if err != nil {
		t.Fatal(err)
	}
	if !st.UnsubmittedDraft || st.InputSeq != 0 {
		t.Fatalf("mid-reply should block draft without bumping seq: %+v", st)
	}
	if _, err := SendReady(t.Context(), info.ID, info.RunID, "mid-reply", st.InputSeq); !errors.Is(err, ErrNotReady) {
		t.Fatalf("SendReady mid-reply = %v, want ErrNotReady", err)
	}
	if _, err := InterruptReady(t.Context(), info.ID, info.RunID, st.InputSeq); !errors.Is(err, ErrNotReady) {
		t.Fatalf("InterruptReady mid-reply/esc = %v, want ErrNotReady", err)
	}
	if _, err := v.Write([]byte("1R")); err != nil {
		t.Fatal(err)
	}
	st, err = Readiness(t.Context(), info.ID, info.RunID)
	if err != nil {
		t.Fatal(err)
	}
	if st.UnsubmittedDraft || st.InputSeq != 0 {
		t.Fatalf("completed split reply dirtied readiness: %+v", st)
	}

	// Split bracketed paste START + embedded CR + split END over live viewer socket.
	for _, chunk := range [][]byte{[]byte("\x1b[20"), []byte("0~draft\rline2"), []byte("\x1b[20"), []byte("1~")} {
		if _, err := v.Write(chunk); err != nil {
			t.Fatal(err)
		}
		st, err = Readiness(t.Context(), info.ID, info.RunID)
		if err != nil {
			t.Fatal(err)
		}
		if !st.UnsubmittedDraft {
			t.Fatalf("chunk %q cleared UnsubmittedDraft before plain CR: %+v", chunk, st)
		}
		if _, err := SendReady(t.Context(), info.ID, info.RunID, "blocked-split-paste", st.InputSeq); !errors.Is(err, ErrNotReady) {
			t.Fatalf("SendReady after chunk %q = %v, want ErrNotReady", chunk, err)
		}
	}
	if bytes.Contains(readCapturedHex(t, logPath), []byte("blocked-split-paste")) || bytes.Contains(readCapturedHex(t, logPath), []byte("mid-reply")) {
		t.Fatalf("refused guarded sends wrote bytes to PTY: %q", readCapturedHex(t, logPath))
	}

	// Plain CR after completed paste submits and unlocks SendReady.
	if _, err := v.Write([]byte("\r")); err != nil {
		t.Fatal(err)
	}
	st, err = Readiness(t.Context(), info.ID, info.RunID)
	if err != nil {
		t.Fatal(err)
	}
	if st.UnsubmittedDraft || st.InputSeq == 0 {
		t.Fatalf("plain CR after split paste did not unlock draft: %+v", st)
	}
	if _, err := SendReady(t.Context(), info.ID, info.RunID, "after-split-paste", st.InputSeq); err != nil {
		t.Fatalf("SendReady after plain CR = %v", err)
	}
	eventually(t, func() bool {
		return bytes.Contains(readCapturedHex(t, logPath), []byte("\x1b[200~after-split-paste\x1b[201~\r"))
	})
}

func TestReadinessFeedPhaseBusyBeyond30Seconds(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	logPath := filepath.Join(t.TempDir(), "input.hex")
	id := "b28a1597-12e6-440e-842c-58986c28b27b"
	runID := strings.Repeat("d", 32)
	cmd := exec.Command(exe, "ready-harness", "raw-bp", logPath, id)
	master, err := pty.StartWithSize(cmd, &pty.Winsize{Cols: 80, Rows: 24})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		_ = master.Close()
	}()
	if err := unix.SetNonblock(int(master.Fd()), true); err != nil {
		t.Fatal(err)
	}
	if err := live.StartPi(id, cmd.Process.Pid); err != nil {
		t.Fatal(err)
	}
	if err := axdir.WriteFileAtomic(axdir.StatePath("pi-tui", strconv.Itoa(cmd.Process.Pid)), []byte(id+"\t"+id), 0600); err != nil {
		t.Fatal(err)
	}

	s := &supervisor{
		spec:    Spec{ID: id, Harness: "pi", Format: "pi"},
		cmd:     cmd,
		master:  master,
		exited:  make(chan struct{}),
		display: newDisplay(80, 24),
		feed:    nativeFeed{source: "pi"},
		claimed: id,
		info:    Info{ID: id, LaunchID: id, RunID: runID, Harness: "pi", Format: "pi", PID: cmd.Process.Pid},
	}
	defer s.display.vt.Close()
	go s.readOutput()

	eventually(t, func() bool {
		s.control.Lock()
		defer s.control.Unlock()
		return s.readyStatus(s.info).PTYReady()
	})

	// Busy lifecycle signals older than 30s (31s and 5m) must NOT expire to idle.
	seq := int64(1)
	for _, tc := range []struct {
		phase string
		tool  string
		errC  string
		age   time.Duration
	}{
		{"working", "", "", 31 * time.Second},
		{"tool", "bash", "", 31 * time.Second},
		{"waiting", "", "", 31 * time.Second},
		{"error", "", "rate", 31 * time.Second},
		{"tool", "go_test", "", 5 * time.Minute},
	} {
		s.feed.mu.Lock()
		s.feed.id = id
		s.feed.last = AgentEvent{
			Source: "pi",
			Seq:    seq,
			At:     time.Now().Add(-tc.age).UnixMilli(),
			Phase:  tc.phase,
			Tool:   tc.tool,
			Error:  tc.errC,
		}
		s.feed.mu.Unlock()
		seq++

		s.control.Lock()
		st := s.readyStatus(s.info)
		_, sendErr := s.sendGuarded(s.info, request{
			Op:             "send_ready",
			ID:             id,
			RunID:          runID,
			Data:           []byte("should-not-send"),
			Enter:          true,
			ExpectInputSeq: st.InputSeq,
		})
		s.control.Unlock()

		if !st.PTYReady() || st.FeedPhase != tc.phase {
			t.Fatalf("phase=%s age=%v: readyStatus=%+v, want PTYReady and FeedPhase=%q", tc.phase, tc.age, st, tc.phase)
		}
		if !errors.Is(sendErr, ErrNotReady) {
			t.Fatalf("phase=%s age=%v: sendGuarded=%v, want ErrNotReady", tc.phase, tc.age, sendErr)
		}
		if s.inputSeq != 0 {
			t.Fatalf("phase=%s age=%v: refused send mutated inputSeq=%d", tc.phase, tc.age, s.inputSeq)
		}
	}
	if got := readCapturedHex(t, logPath); len(got) != 0 {
		t.Fatalf("busy feed >30s allowed bytes onto PTY: %q", got)
	}

	// Unrelated Session ID's feed event must not leak onto this Session.
	s.feed.mu.Lock()
	s.feed.id = "other-session-id"
	s.feed.last = AgentEvent{Source: "pi", Seq: seq, At: time.Now().Add(-31 * time.Second).UnixMilli(), Phase: "working"}
	s.feed.mu.Unlock()
	seq++
	s.control.Lock()
	if got := s.readyStatus(s.info).FeedPhase; got != "" {
		s.control.Unlock()
		t.Fatalf("foreign session feed leaked phase %q", got)
	}
	s.control.Unlock()

	// Transition to explicit idle lifecycle event unlocks sendGuarded, while
	// still enforcing the ExpectInputSeq guard and viewer sequence framing.
	s.feed.mu.Lock()
	s.feed.id = id
	s.feed.last = AgentEvent{Source: "pi", Seq: seq, At: time.Now().UnixMilli(), Phase: "idle"}
	s.feed.mu.Unlock()

	s.control.Lock()
	// Split terminal reply mid-sequence blocks both sendGuarded and interruptGuarded,
	// then cleanly clears without advancing InputSeq once completed.
	s.noteViewerWrite([]byte("\x1b[24;"))
	if _, err := s.sendGuarded(s.info, request{Op: "send_ready", ID: id, RunID: runID, Data: []byte("mid"), Enter: true, ExpectInputSeq: s.inputSeq}); !errors.Is(err, ErrNotReady) {
		s.control.Unlock()
		t.Fatalf("sendGuarded mid-reply = %v, want ErrNotReady", err)
	}
	if _, err := s.interruptGuarded(s.info, request{Op: "interrupt_ready", ID: id, RunID: runID, Interrupt: true, ExpectInputSeq: s.inputSeq}); !errors.Is(err, ErrNotReady) {
		s.control.Unlock()
		t.Fatalf("interruptGuarded mid-reply = %v, want ErrNotReady", err)
	}
	s.noteViewerWrite([]byte("1R"))
	if s.inputSeq != 0 || s.viewer.hasDraft() {
		s.control.Unlock()
		t.Fatalf("completed split reply left dirty state: seq=%d draft=%v", s.inputSeq, s.viewer.hasDraft())
	}

	// Split paste start + embedded CR blocks sendGuarded until END + plain CR.
	s.noteViewerWrite([]byte("\x1b[20"))
	s.noteViewerWrite([]byte("0~draft\r"))
	if _, err := s.sendGuarded(s.info, request{Op: "send_ready", ID: id, RunID: runID, Data: []byte("paste-block"), Enter: true, ExpectInputSeq: s.inputSeq}); !errors.Is(err, ErrNotReady) {
		s.control.Unlock()
		t.Fatalf("sendGuarded during split paste = %v, want ErrNotReady", err)
	}
	s.noteViewerWrite([]byte("\x1b[201~"))
	if _, err := s.sendGuarded(s.info, request{Op: "send_ready", ID: id, RunID: runID, Data: []byte("paste-block2"), Enter: true, ExpectInputSeq: s.inputSeq}); !errors.Is(err, ErrNotReady) {
		s.control.Unlock()
		t.Fatalf("sendGuarded after paste END before CR = %v, want ErrNotReady", err)
	}
	s.noteViewerWrite([]byte("\r"))

	st := s.readyStatus(s.info)
	if st.FeedPhase != "idle" || st.UnsubmittedDraft {
		s.control.Unlock()
		t.Fatalf("expected idle clean state after plain CR, got %+v", st)
	}
	if _, err := s.sendGuarded(s.info, request{
		Op: "send_ready", ID: id, RunID: runID, Data: []byte("stale-seq"), Enter: true, ExpectInputSeq: st.InputSeq - 1,
	}); !errors.Is(err, ErrNotReady) {
		s.control.Unlock()
		t.Fatalf("stale ExpectInputSeq after idle = %v, want ErrNotReady", err)
	}
	gotSeq, err := s.sendGuarded(s.info, request{
		Op: "send_ready", ID: id, RunID: runID, Data: []byte("after-31s-idle"), Enter: true, ExpectInputSeq: st.InputSeq,
	})
	s.control.Unlock()
	if err != nil || gotSeq != st.InputSeq+1 {
		t.Fatalf("sendGuarded after idle = seq=%d err=%v, want seq=%d nil", gotSeq, err, st.InputSeq+1)
	}
	eventually(t, func() bool {
		return bytes.Contains(readCapturedHex(t, logPath), []byte("\x1b[200~after-31s-idle\x1b[201~\r"))
	})
}

func TestSendReadyReceiptValidation(t *testing.T) {
	spec := isolate(t)
	dir, err := runtimeDir(false)
	if err != nil {
		t.Fatal(err)
	}
	info := Info{ID: spec.ID, RunID: strings.Repeat("c", 32)}
	l, err := net.ListenUnix("unix", &net.UnixAddr{Name: filepath.Join(dir, info.RunID+".sock"), Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()

	for _, tc := range []struct {
		name string
		ack  reply
		want error
	}{
		{"valid not ready", result(info, ErrNotReady), ErrNotReady},
		{"contradictory staged and not ready", reply{Info: info, Error: "bad", Staged: true, NotReady: true}, ErrDeliveryUnknown},
		{"empty error with not ready", reply{Info: info, NotReady: true}, ErrDeliveryUnknown},
		{"missing input seq on success", reply{Info: info, InputSeq: 0}, ErrDeliveryUnknown},
		{"non-monotonic input seq on success", reply{Info: info, InputSeq: 2}, ErrDeliveryUnknown},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := l.SetDeadline(time.Now().Add(2 * time.Second)); err != nil {
				t.Fatal(err)
			}
			done := make(chan error, 1)
			go func() {
				c, err := l.AcceptUnix()
				if err == nil {
					defer c.Close()
					var req request
					if err = readMessage(c, &req); err == nil {
						err = writeMessage(c, tc.ack)
					}
				}
				done <- err
			}()
			_, err := SendReady(t.Context(), info.ID, info.RunID, "msg", 2)
			if peerErr := <-done; peerErr != nil || !errors.Is(err, tc.want) {
				t.Fatalf("SendReady = %v, want %v; peer = %v", err, tc.want, peerErr)
			}
		})
	}
}
