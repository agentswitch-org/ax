package messageorigin

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestRecordSendPrivacyAndPermissions(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "message-origin")
	const secret = "TOP-SECRET-PROMPT-TOKEN-9f3a8c"
	now := time.Now().UTC().Truncate(time.Millisecond)

	err := RecordSendInDir(dir, SendEvent{
		SessionID:       "sess-target-1",
		Origin:          OriginAgent,
		SenderSessionID: "sess-sender-1",
		Text:            "  " + secret + "\r\n",
		SentAt:          now,
		DeliveredAt:     now.Add(20 * time.Millisecond),
	})
	if err != nil {
		t.Fatalf("RecordSendInDir: %v", err)
	}

	if runtime.GOOS != "windows" {
		st, err := os.Stat(dir)
		if err != nil {
			t.Fatalf("stat dir: %v", err)
		}
		if st.Mode().Perm() != 0o700 {
			t.Fatalf("dir mode = %o, want 0700", st.Mode().Perm())
		}
	}

	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("readdir: %v", err)
	}
	foundJSON := false
	for _, e := range entries {
		if strings.Contains(e.Name(), secret) || strings.Contains(e.Name(), "sess-target-1") {
			t.Fatalf("filename leaked raw prompt or session ID: %q", e.Name())
		}
		if !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		foundJSON = true
		p := filepath.Join(dir, e.Name())
		if runtime.GOOS != "windows" {
			st, err := os.Stat(p)
			if err != nil {
				t.Fatalf("stat file: %v", err)
			}
			if st.Mode().Perm() != 0o600 {
				t.Fatalf("file mode = %o, want 0600", st.Mode().Perm())
			}
		}
		raw, err := os.ReadFile(p)
		if err != nil {
			t.Fatalf("read file: %v", err)
		}
		if strings.Contains(string(raw), secret) {
			t.Fatalf("persisted metadata leaked raw message text: %s", raw)
		}
	}
	if !foundJSON {
		t.Fatal("expected persisted JSON file")
	}

	ov := LoadDir(dir)
	origin, sender := ov.Lookup("sess-target-1", 4, now.Add(150*time.Millisecond), secret)
	if origin != OriginAgent || sender != "sess-sender-1" {
		t.Fatalf("Lookup = (%q, %q), want (%q, %q)", origin, sender, OriginAgent, "sess-sender-1")
	}
}

func TestReadPathZeroSideEffects(t *testing.T) {
	base := t.TempDir()
	missingDir := filepath.Join(base, "nonexistent", "message-origin")

	ov := LoadDir(missingDir)
	if origin, sender := ov.Lookup("sess-historic", 1, time.Now().UTC(), "hello"); origin != "" || sender != "" {
		t.Fatalf("historic lookup = (%q, %q), want empty", origin, sender)
	}
	if _, err := os.Stat(filepath.Join(base, "nonexistent")); !os.IsNotExist(err) {
		t.Fatalf("read path created missing directory: err=%v", err)
	}

	// Verify Load() against isolated XDG_STATE_HOME also does not create dirs.
	stateRoot := filepath.Join(t.TempDir(), "state")
	t.Setenv("XDG_STATE_HOME", stateRoot)
	ov2 := Load()
	if origin, sender := ov2.Lookup("sess-historic", 1, time.Now().UTC(), "hello"); origin != "" || sender != "" {
		t.Fatalf("Load().Lookup = (%q, %q), want empty", origin, sender)
	}
	if _, err := os.Stat(stateRoot); !os.IsNotExist(err) {
		t.Fatalf("Load().Lookup created state dir: err=%v", err)
	}
}

func TestValidationAndRejection(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "origin")
	now := time.Now().UTC()

	// Programmatic RecordSend must never accept OriginHuman.
	if err := RecordSendInDir(dir, SendEvent{
		SessionID: "sess-1", Origin: OriginHuman, Text: "hi", SentAt: now,
	}); err == nil {
		t.Fatal("expected error recording OriginHuman via RecordSend")
	}
	// OriginAgent must require a valid sender session ID.
	if err := RecordSendInDir(dir, SendEvent{
		SessionID: "sess-1", Origin: OriginAgent, SenderSessionID: "", Text: "hi", SentAt: now,
	}); err == nil {
		t.Fatal("expected error recording OriginAgent without SenderSessionID")
	}
	if err := RecordSendInDir(dir, SendEvent{
		SessionID: "sess-1", Origin: OriginAgent, SenderSessionID: "../escape", Text: "hi", SentAt: now,
	}); err == nil {
		t.Fatal("expected error recording OriginAgent with invalid SenderSessionID")
	}
	// Empty/whitespace text rejected.
	if err := RecordSendInDir(dir, SendEvent{
		SessionID: "sess-1", Origin: OriginAutomation, Text: "  \r\n\t ", SentAt: now,
	}); err == nil {
		t.Fatal("expected error recording empty text")
	}
	// Path traversal or remote host/id rejected.
	for _, bad := range []string{"", "../bad", "host/sess-1", "a\\b"} {
		if err := RecordSendInDir(dir, SendEvent{
			SessionID: bad, Origin: OriginAutomation, Text: "hi", SentAt: now,
		}); err == nil {
			t.Fatalf("expected error for invalid session ID %q", bad)
		}
		if err := RecordNativeSubmitInDir(dir, bad, "run1", now); err == nil {
			t.Fatalf("expected error for invalid native submit session ID %q", bad)
		}
	}
	// Automation record must strip any stray SenderSessionID.
	if err := RecordSendInDir(dir, SendEvent{
		SessionID: "sess-auto", Origin: OriginAutomation, SenderSessionID: "should-be-stripped", Text: "run checks", SentAt: now,
	}); err != nil {
		t.Fatalf("RecordSendInDir automation: %v", err)
	}
	ov := LoadDir(dir)
	if origin, sender := ov.Lookup("sess-auto", 1, now.Add(50*time.Millisecond), "run checks"); origin != OriginAutomation || sender != "" {
		t.Fatalf("automation lookup = (%q, %q), want (%q, %q)", origin, sender, OriginAutomation, "")
	}
}

func TestDuplicatesIdempotencyAndConflictFailClosed(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "origin")
	t0 := time.Date(2026, 12, 28, 12, 0, 10, 0, time.UTC)

	// Single send: matches turn 1, must NOT match a second identical turn 2.
	if err := RecordSendInDir(dir, SendEvent{
		SessionID: "sess-dup", Origin: OriginAgent, SenderSessionID: "agent-a",
		Text: "continue", SentAt: t0, DeliveredAt: t0.Add(10 * time.Millisecond),
	}); err != nil {
		t.Fatal(err)
	}
	ov := LoadDir(dir)
	// Repeated lookup on the exact same (seq=1) is idempotent.
	for range 3 {
		origin, sender := ov.Lookup("sess-dup", 1, t0.Add(200*time.Millisecond), "continue")
		if origin != OriginAgent || sender != "agent-a" {
			t.Fatalf("idempotent turn 1 = (%q, %q), want (agent, agent-a)", origin, sender)
		}
	}
	// Distinct turn seq=2 with identical text must not reuse the single send.
	if origin, sender := ov.Lookup("sess-dup", 2, t0.Add(1*time.Second), "continue"); origin != "" || sender != "" {
		t.Fatalf("second identical turn stole single send: (%q, %q)", origin, sender)
	}

	// Two sequential sends with identical text from different origins.
	if err := RecordSendInDir(dir, SendEvent{
		SessionID: "sess-seq", Origin: OriginAgent, SenderSessionID: "agent-a",
		Text: "ok", SentAt: t0, DeliveredAt: t0.Add(10 * time.Millisecond),
	}); err != nil {
		t.Fatal(err)
	}
	if err := RecordSendInDir(dir, SendEvent{
		SessionID: "sess-seq", Origin: OriginAutomation,
		Text: "ok", SentAt: t0.Add(3 * time.Second), DeliveredAt: t0.Add(3*time.Second + 10*time.Millisecond),
	}); err != nil {
		t.Fatal(err)
	}
	ov2 := LoadDir(dir)
	if origin, sender := ov2.Lookup("sess-seq", 10, t0.Add(100*time.Millisecond), "ok"); origin != OriginAgent || sender != "agent-a" {
		t.Fatalf("turn 10 = (%q, %q), want (agent, agent-a)", origin, sender)
	}
	if origin, sender := ov2.Lookup("sess-seq", 12, t0.Add(3200*time.Millisecond), "ok"); origin != OriginAutomation || sender != "" {
		t.Fatalf("turn 12 = (%q, %q), want (automation, '')", origin, sender)
	}

	// Conflicting concurrent sends of identical text within same instant fail closed.
	if err := RecordSendInDir(dir, SendEvent{
		SessionID: "sess-conflict", Origin: OriginAgent, SenderSessionID: "agent-a",
		Text: "go", SentAt: t0, DeliveredAt: t0.Add(5 * time.Millisecond),
	}); err != nil {
		t.Fatal(err)
	}
	if err := RecordSendInDir(dir, SendEvent{
		SessionID: "sess-conflict", Origin: OriginAgent, SenderSessionID: "agent-b",
		Text: "go", SentAt: t0.Add(20 * time.Millisecond), DeliveredAt: t0.Add(25 * time.Millisecond),
	}); err != nil {
		t.Fatal(err)
	}
	ov3 := LoadDir(dir)
	if origin, sender := ov3.Lookup("sess-conflict", 1, t0.Add(100*time.Millisecond), "go"); origin != "" || sender != "" {
		t.Fatalf("conflicting concurrent sends must fail closed, got (%q, %q)", origin, sender)
	}
}

func TestWholeSecondTruncationAndMinSeqAndHistoric(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "origin")
	sent := time.Date(2026, 12, 28, 12, 0, 10, 850_000_000, time.UTC)

	if err := RecordSendInDir(dir, SendEvent{
		SessionID: "sess-time", Origin: OriginAutomation, Text: "status",
		SentAt: sent, DeliveredAt: sent.Add(20 * time.Millisecond), MinSeq: 5,
	}); err != nil {
		t.Fatal(err)
	}
	ov := LoadDir(dir)

	// Untimestamped turn must never match.
	if origin, sender := ov.Lookup("sess-time", 6, time.Time{}, "status"); origin != "" || sender != "" {
		t.Fatalf("untimestamped turn matched: (%q, %q)", origin, sender)
	}
	// Historic turn before MinSeq must never match.
	if origin, sender := ov.Lookup("sess-time", 5, sent.Truncate(time.Second), "status"); origin != "" || sender != "" {
		t.Fatalf("turn <= MinSeq matched: (%q, %q)", origin, sender)
	}
	// Historic turn long before send must never match.
	if origin, sender := ov.Lookup("sess-time", 6, sent.Add(-10*time.Second), "status"); origin != "" || sender != "" {
		t.Fatalf("old turn matched: (%q, %q)", origin, sender)
	}
	// Stale future turn long after send must never match.
	if origin, sender := ov.Lookup("sess-time", 7, sent.Add(45*time.Second), "status"); origin != "" || sender != "" {
		t.Fatalf("stale future turn matched: (%q, %q)", origin, sender)
	}
	// Whole-second truncated RFC3339 timestamp right at the send second matches.
	if origin, sender := ov.Lookup("sess-time", 8, sent.Truncate(time.Second), "status"); origin != OriginAutomation || sender != "" {
		t.Fatalf("whole-second truncated turn = (%q, %q), want (automation, '')", origin, sender)
	}
}

func TestNativeSubmitCorrelationAndContestedWindow(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "origin")
	t0 := time.Date(2026, 12, 28, 12, 0, 10, 0, time.UTC)

	// Uncontested native submit -> human, consumed once.
	if err := RecordNativeSubmitInDir(dir, "sess-human", "0123456789abcdef0123456789abcdef", t0); err != nil {
		t.Fatal(err)
	}
	ov := LoadDir(dir)
	if origin, sender := ov.Lookup("sess-human", 1, t0.Add(300*time.Millisecond), "typed by user"); origin != OriginHuman || sender != "" {
		t.Fatalf("native submit lookup = (%q, %q), want (human, '')", origin, sender)
	}
	// Second turn in window has no second submit marker -> unknown.
	if origin, sender := ov.Lookup("sess-human", 2, t0.Add(500*time.Millisecond), "unexpected extra turn"); origin != "" || sender != "" {
		t.Fatalf("second turn reused native submit: (%q, %q)", origin, sender)
	}

	// Out-of-window turn (> 5s) must not attribute human.
	if err := RecordNativeSubmitInDir(dir, "sess-late", "run1", t0); err != nil {
		t.Fatal(err)
	}
	ovLate := LoadDir(dir)
	if origin, sender := ovLate.Lookup("sess-late", 1, t0.Add(6*time.Second), "late message"); origin != "" || sender != "" {
		t.Fatalf("late turn attributed human: (%q, %q)", origin, sender)
	}

	// Unknown-origin AX send suppressor blocks nearby native submit marker.
	if err := RecordNativeSubmitInDir(dir, "sess-suppress", "run1", t0); err != nil {
		t.Fatal(err)
	}
	if err := RecordSendInDir(dir, SendEvent{
		SessionID: "sess-suppress", Origin: OriginUnknown, Text: "http api prompt",
		SentAt: t0.Add(200 * time.Millisecond), DeliveredAt: t0.Add(250 * time.Millisecond),
	}); err != nil {
		t.Fatal(err)
	}
	ovSup := LoadDir(dir)
	if origin, sender := ovSup.Lookup("sess-suppress", 1, t0.Add(350*time.Millisecond), "http api prompt"); origin != "" || sender != "" {
		t.Fatalf("unknown AX send suppressor leaked origin: (%q, %q)", origin, sender)
	}
	// Even a different-text turn in the same contested window must not claim human.
	if origin, sender := ovSup.Lookup("sess-suppress", 2, t0.Add(400*time.Millisecond), "other text"); origin != "" || sender != "" {
		t.Fatalf("contested native window must fail closed, got (%q, %q)", origin, sender)
	}
}

func TestRotationPruningAndCorruptFiles(t *testing.T) {
	origSends, origSubmits, origTracked := maxSendsPerSession, maxSubmitsPerSession, maxTrackedSessions
	maxSendsPerSession, maxSubmitsPerSession, maxTrackedSessions = 4, 3, 3
	t.Cleanup(func() {
		maxSendsPerSession, maxSubmitsPerSession, maxTrackedSessions = origSends, origSubmits, origTracked
	})

	dir := filepath.Join(t.TempDir(), "origin")
	base := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)

	// Write 6 sends (limit 4): oldest 2 rotate out, newest 4 stay.
	for i := range 6 {
		ts := base.Add(time.Duration(i*60) * time.Second)
		if err := RecordSendInDir(dir, SendEvent{
			SessionID: "sess-rot", Origin: OriginAutomation, Text: fmt.Sprintf("msg-%d", i),
			SentAt: ts, DeliveredAt: ts,
		}); err != nil {
			t.Fatal(err)
		}
	}
	// Write 5 native submits (limit 3): oldest 2 rotate out, newest 3 stay.
	for i := range 5 {
		ts := base.Add(time.Duration(1000+i*60) * time.Second)
		if err := RecordNativeSubmitInDir(dir, "sess-rot", "run1", ts); err != nil {
			t.Fatal(err)
		}
	}
	ov := LoadDir(dir)
	if o, _ := ov.Lookup("sess-rot", 1, base.Add(100*time.Millisecond), "msg-0"); o != "" {
		t.Fatalf("rotated-out send msg-0 still matched: %q", o)
	}
	if o, _ := ov.Lookup("sess-rot", 2, base.Add(5*60*time.Second+100*time.Millisecond), "msg-5"); o != OriginAutomation {
		t.Fatalf("newest send msg-5 = %q, want automation", o)
	}
	if o, _ := ov.Lookup("sess-rot", 3, base.Add(1000*time.Second+100*time.Millisecond), "old human"); o != "" {
		t.Fatalf("rotated-out submit 0 still matched: %q", o)
	}
	if o, _ := ov.Lookup("sess-rot", 4, base.Add((1000+4*60)*time.Second+100*time.Millisecond), "new human"); o != OriginHuman {
		t.Fatalf("newest submit 4 = %q, want human", o)
	}

	// Tracked session file pruning at maxTrackedSessions=3.
	for i := range 5 {
		ts := base.Add(time.Duration(i) * time.Second)
		if err := RecordSendInDir(dir, SendEvent{
			SessionID: fmt.Sprintf("sess-prune-%d", i), Origin: OriginAutomation, Text: "x", SentAt: ts,
		}); err != nil {
			t.Fatal(err)
		}
		time.Sleep(5 * time.Millisecond)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	jsonCount := 0
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".json") {
			jsonCount++
		}
	}
	if jsonCount > maxTrackedSessions {
		t.Fatalf("pruned jsonCount = %d, want <= %d", jsonCount, maxTrackedSessions)
	}

	// Corrupt and tampered files fail closed on read without deleting or rewriting.
	corruptPath := sessionFilePath(dir, "sess-corrupt")
	if err := os.WriteFile(corruptPath, []byte("{not-json"), 0o600); err != nil {
		t.Fatal(err)
	}
	tamperedPath := sessionFilePath(dir, "sess-tampered")
	if err := os.WriteFile(tamperedPath, []byte(`{"version":1,"session_id":"other-session","sends":[{"id":1,"origin":"human","digest":"`+Digest("x")+`","sent_at_ns":1,"delivered_ns":1}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	ovBad := LoadDir(dir)
	if o, s := ovBad.Lookup("sess-corrupt", 1, base, "x"); o != "" || s != "" {
		t.Fatalf("corrupt file returned (%q, %q)", o, s)
	}
	if o, s := ovBad.Lookup("sess-tampered", 1, base, "x"); o != "" || s != "" {
		t.Fatalf("tampered file returned (%q, %q)", o, s)
	}
	if _, err := os.Stat(corruptPath); err != nil {
		t.Fatalf("read path modified corrupt file: %v", err)
	}
}

func TestConcurrentRecordAndLookupRace(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "origin")
	base := time.Now().UTC()

	var wg sync.WaitGroup
	for g := range 4 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := range 10 {
				ts := base.Add(time.Duration(id*100+i) * time.Millisecond)
				_ = RecordSendInDir(dir, SendEvent{
					SessionID:       "sess-race",
					Origin:          OriginAgent,
					SenderSessionID: fmt.Sprintf("agent-%d", id),
					Text:            fmt.Sprintf("turn-%d-%d", id, i),
					SentAt:          ts,
					DeliveredAt:     ts,
				})
				_ = RecordNativeSubmitInDir(dir, "sess-race-human", "run1", ts)
			}
		}(g)
	}
	ov := LoadDir(dir)
	for g := range 4 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := range 10 {
				ts := base.Add(time.Duration(id*100+i) * time.Millisecond)
				_, _ = ov.Lookup("sess-race", id*100+i+1, ts, fmt.Sprintf("turn-%d-%d", id, i))
				_, _ = ov.Lookup("sess-race-human", id*100+i+1, ts, "typed")
			}
		}(g)
	}
	wg.Wait()
}

func TestResolveWindowDeterminismAmbiguityAndBounds(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "origin")
	t0 := time.Date(2026, 12, 28, 12, 0, 10, 0, time.UTC)

	// 1. Native submit: turn 1 consumes submit, turn 2 must stay empty even when
	//    only turn 2 is looked up (or looked up before turn 1).
	if err := RecordNativeSubmitInDir(dir, "sess-det", "run1", t0); err != nil {
		t.Fatal(err)
	}
	allTurns := []CandidateTurn{
		{Seq: 1, Timestamp: t0.Add(100 * time.Millisecond), Text: "first human"},
		{Seq: 2, Timestamp: t0.Add(1200 * time.Millisecond), Text: "second unattributed"},
	}

	// Simulate querying ONLY turn 2 (e.g. LatestOnly or Contains:"second").
	ovFiltered := LoadDir(dir)
	win, resolved, ok := ovFiltered.EvidenceWindowFor("sess-det", allTurns[1].Timestamp)
	if !ok || resolved {
		t.Fatalf("EvidenceWindowFor = (%+v, resolved=%v, ok=%v), want ok=true resolved=false", win, resolved, ok)
	}
	// Pass turns in reverse order to prove canonical chronological sorting.
	ovFiltered.ResolveWindow("sess-det", win, []CandidateTurn{allTurns[1], allTurns[0]}, false)
	if _, resolved, ok = ovFiltered.EvidenceWindowFor("sess-det", allTurns[1].Timestamp); !ok || !resolved {
		t.Fatalf("expected window marked resolved after ResolveWindow")
	}
	if o, s := ovFiltered.Lookup("sess-det", 2, allTurns[1].Timestamp, allTurns[1].Text); o != "" || s != "" {
		t.Fatalf("turn 2 stole native submit under filtered lookup: (%q, %q)", o, s)
	}
	if o, s := ovFiltered.Lookup("sess-det", 1, allTurns[0].Timestamp, allTurns[0].Text); o != OriginHuman || s != "" {
		t.Fatalf("turn 1 = (%q, %q), want (human, '')", o, s)
	}

	// 2. Tied-timestamp native submit ambiguity fails closed AND retires submit
	//    so a later turn in the 5s window cannot steal it.
	if err := RecordNativeSubmitInDir(dir, "sess-tie-human", "run1", t0.Add(400*time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	tieTurns := []CandidateTurn{
		{Seq: 1, Timestamp: t0, Text: "same-sec-1"},
		{Seq: 2, Timestamp: t0, Text: "same-sec-2"},
		{Seq: 3, Timestamp: t0.Add(2 * time.Second), Text: "later-turn"},
	}
	ovTie := LoadDir(dir)
	wTie, _, ok := ovTie.EvidenceWindowFor("sess-tie-human", tieTurns[0].Timestamp)
	if !ok {
		t.Fatal("expected evidence window for sess-tie-human")
	}
	ovTie.ResolveWindow("sess-tie-human", wTie, tieTurns, false)
	for _, ct := range tieTurns {
		if o, s := ovTie.Lookup("sess-tie-human", ct.Seq, ct.Timestamp, ct.Text); o != "" || s != "" {
			t.Fatalf("tied native submit seq=%d must fail closed, got (%q, %q)", ct.Seq, o, s)
		}
	}

	// 3. Tied-timestamp identical-digest exact send ambiguity fails closed AND
	//    retires send so a later identical turn cannot steal it.
	if err := RecordSendInDir(dir, SendEvent{
		SessionID: "sess-tie-send", Origin: OriginAgent, SenderSessionID: "coord",
		Text: "continue", SentAt: t0, DeliveredAt: t0,
	}); err != nil {
		t.Fatal(err)
	}
	tieSendTurns := []CandidateTurn{
		{Seq: 1, Timestamp: t0, Text: "continue"},
		{Seq: 2, Timestamp: t0, Text: "continue"},
		{Seq: 3, Timestamp: t0.Add(2 * time.Second), Text: "continue"},
	}
	ovTieSend := LoadDir(dir)
	wTieSend, _, ok := ovTieSend.EvidenceWindowFor("sess-tie-send", tieSendTurns[0].Timestamp)
	if !ok {
		t.Fatal("expected evidence window for sess-tie-send")
	}
	ovTieSend.ResolveWindow("sess-tie-send", wTieSend, tieSendTurns, false)
	for _, ct := range tieSendTurns {
		if o, s := ovTieSend.Lookup("sess-tie-send", ct.Seq, ct.Timestamp, ct.Text); o != "" || s != "" {
			t.Fatalf("tied exact send seq=%d must fail closed, got (%q, %q)", ct.Seq, o, s)
		}
	}

	// 4. Sub-second negative slack must prefer turn AFTER submit over earlier turn.
	if err := RecordNativeSubmitInDir(dir, "sess-prior", "run1", t0.Add(300*time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	priorTurns := []CandidateTurn{
		{Seq: 1, Timestamp: t0.Add(150 * time.Millisecond), Text: "earlier-turn"},
		{Seq: 2, Timestamp: t0.Add(350 * time.Millisecond), Text: "real-human-turn"},
	}
	ovPrior := LoadDir(dir)
	wPrior, _, ok := ovPrior.EvidenceWindowFor("sess-prior", priorTurns[0].Timestamp)
	if !ok {
		t.Fatal("expected evidence window for sess-prior")
	}
	ovPrior.ResolveWindow("sess-prior", wPrior, priorTurns, false)
	if o, _ := ovPrior.Lookup("sess-prior", 1, priorTurns[0].Timestamp, priorTurns[0].Text); o != "" {
		t.Fatalf("earlier turn stole submit from post-submit turn: %q", o)
	}
	if o, _ := ovPrior.Lookup("sess-prior", 2, priorTurns[1].Timestamp, priorTurns[1].Text); o != OriginHuman {
		t.Fatalf("post-submit turn = %q, want human", o)
	}

	// 5. Truncated window (> MaxWindowCandidateTurns) fails closed.
	if err := RecordNativeSubmitInDir(dir, "sess-trunc", "run1", t0); err != nil {
		t.Fatal(err)
	}
	ovTrunc := LoadDir(dir)
	wTrunc, _, ok := ovTrunc.EvidenceWindowFor("sess-trunc", t0.Add(50*time.Millisecond))
	if !ok {
		t.Fatal("expected window for sess-trunc")
	}
	ovTrunc.ResolveWindow("sess-trunc", wTrunc, []CandidateTurn{{Seq: 1, Timestamp: t0.Add(50 * time.Millisecond), Text: "hi"}}, true)
	if o, _ := ovTrunc.Lookup("sess-trunc", 1, t0.Add(50*time.Millisecond), "hi"); o != "" {
		t.Fatalf("truncated window must fail closed, got %q", o)
	}

	// 6. Disjoint windows and zero-allocation fast path (no Digest on empty/out-of-window turns).
	day1 := time.Date(2026, 1, 1, 10, 0, 0, 0, time.UTC)
	day10 := time.Date(2026, 1, 10, 10, 0, 0, 0, time.UTC)
	if err := RecordNativeSubmitInDir(dir, "sess-disjoint", "run1", day1); err != nil {
		t.Fatal(err)
	}
	if err := RecordNativeSubmitInDir(dir, "sess-disjoint", "run2", day10); err != nil {
		t.Fatal(err)
	}
	ovDisj := LoadDir(dir)
	// Warm negative cache for empty session and load sess-disjoint once.
	_, _ = ovDisj.Lookup("sess-empty", 1, day1, "historic")
	w1, _, ok1 := ovDisj.EvidenceWindowFor("sess-disjoint", day1.Add(100*time.Millisecond))
	w2, _, ok2 := ovDisj.EvidenceWindowFor("sess-disjoint", day10.Add(100*time.Millisecond))
	if !ok1 || !ok2 || !w1.End.Before(w2.Start) {
		t.Fatalf("expected strictly disjoint windows, got w1=%+v (%v) w2=%+v (%v)", w1, ok1, w2, ok2)
	}
	// Mid-gap timestamp must report no evidence window.
	gapTS := time.Date(2026, 1, 5, 10, 0, 0, 0, time.UTC)
	if _, _, okGap := ovDisj.EvidenceWindowFor("sess-disjoint", gapTS); okGap {
		t.Fatal("expected no evidence window in gap between day1 and day10")
	}
	// Large message with CRs that would allocate heavily if NormalizeText/Digest ran before bounds checks.
	hugeText := strings.Repeat("historic line\r\n", 200)
	if allocs := testing.AllocsPerRun(50, func() {
		o, s := ovDisj.Lookup("sess-empty", 1, gapTS, hugeText)
		if o != "" || s != "" {
			t.Fatal("unexpected attribution on empty session")
		}
	}); allocs != 0 {
		t.Fatalf("empty-session Lookup allocated %.1f times (digest ran before empty check?)", allocs)
	}
	if allocs := testing.AllocsPerRun(50, func() {
		o, s := ovDisj.Lookup("sess-disjoint", 99, gapTS, hugeText)
		if o != "" || s != "" {
			t.Fatal("unexpected attribution in gap")
		}
	}); allocs != 0 {
		t.Fatalf("out-of-window Lookup allocated %.1f times (digest ran before bounds check?)", allocs)
	}
}
