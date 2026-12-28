package relayagent

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/agentswitch-org/ax/internal/peerlink"
	"github.com/agentswitch-org/ax/internal/service"
)

func TestHandleRPCDecodeLocationAndLimits(t *testing.T) {
	a, err := New(Options{
		ServerURL: "http://127.0.0.1:7742",
		Token:     "test-token",
		Service:   service.New(service.Options{LocalOnly: true}),
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ctx := context.Background()

	expectRPC := func(method string, raw string, wantCode, wantSubstr string) {
		t.Helper()
		_, err := a.handleRPC(ctx, method, json.RawMessage(raw))
		var re *peerlink.RPCError
		if !errors.As(err, &re) {
			t.Fatalf("%s(%s): expected *peerlink.RPCError, got %v", method, raw, err)
		}
		if re.Code != wantCode || !strings.Contains(re.Message, wantSubstr) {
			t.Fatalf("%s(%s): got code=%q msg=%q, want code=%q substr=%q", method, raw, re.Code, re.Message, wantCode, wantSubstr)
		}
	}

	// Unknown method & malformed JSON handling.
	expectRPC("nope.method", `{}`, peerlink.ErrCodeInvalidInput, `unknown rpc method "nope.method"`)
	expectRPC(peerlink.MethodAgentFeed, `{bad`, peerlink.ErrCodeInvalidInput, "invalid feed request")
	expectRPC(peerlink.MethodKill, `{bad`, peerlink.ErrCodeInvalidInput, "")

	// Local-only session ID enforcement across dispatched session methods.
	for _, method := range []string{
		peerlink.MethodTurns,
		peerlink.MethodResume,
		peerlink.MethodKill,
		peerlink.MethodControlRun,
		peerlink.MethodSetMeta,
		peerlink.MethodSetPermissions,
		peerlink.MethodHistoryPage,
		peerlink.MethodForkLocal,
		peerlink.MethodExportIR,
		peerlink.MethodExportIRBegin,
		peerlink.MethodMediaOpen,
	} {
		expectRPC(method, `{"session_id":"peer/remote-1"}`, peerlink.ErrCodeInvalidInput, "local session ids")
		expectRPC(method, `{"session_id":""}`, peerlink.ErrCodeInvalidInput, "session id is required")
	}

	// MethodSend rejects run_id; MethodStageDraft requires run_id and forbids enter/interrupt.
	expectRPC(peerlink.MethodSend, `{"session_id":"local-1","text":"hi","run_id":"run-1"}`, peerlink.ErrCodeInvalidInput, "")
	expectRPC(peerlink.MethodStageDraft, `{"id":"local-1","text":"hi"}`, peerlink.ErrCodeInvalidInput, "")
	expectRPC(peerlink.MethodStageDraft, `{"id":"local-1","text":"hi","run_id":"run-1","enter":true}`, peerlink.ErrCodeInvalidInput, "")
	expectRPC(peerlink.MethodStageDraft, `{"id":"local-1","text":"hi","run_id":"run-1","interrupt":true}`, peerlink.ErrCodeInvalidInput, "")
	expectRPC(peerlink.MethodStageDraft, `{"id":"peer/remote-1","text":"hi","run_id":"run-1"}`, peerlink.ErrCodeInvalidInput, "local session ids")

	// Location conversion round-trip (nil and populated).
	if toServiceLocation(nil) != nil || toPeerLocation(nil) != nil {
		t.Fatal("nil location conversion must return nil")
	}
	orig := &peerlink.TargetLocation{
		Instance: "tmux:default", SessionID: "$1", Session: "work", WindowID: "@2", Window: "api", DisplayPath: "work / api",
	}
	roundTrip := toPeerLocation(toServiceLocation(orig))
	if *roundTrip != *orig {
		t.Fatalf("location round-trip = %+v, want %+v", *roundTrip, *orig)
	}

	// Transfer size, chunk cap, and concurrency bounds remain intact.
	expectRPC(peerlink.MethodImportIRBegin, `{"size":0}`, peerlink.ErrCodeInvalidInput, "out of bounds")
	expectRPC(peerlink.MethodImportIRBegin, `{"size":67108865}`, peerlink.ErrCodeInvalidInput, "out of bounds")
	expectRPC(peerlink.MethodUploadBegin, `{"session_id":"peer/x","size":10}`, peerlink.ErrCodeInvalidInput, "local session ids")
	expectRPC(peerlink.MethodUploadBegin, `{"size":0}`, peerlink.ErrCodeInvalidInput, "out of bounds")
	expectRPC(peerlink.MethodUploadBegin, `{"size":52428801}`, peerlink.ErrCodeInvalidInput, "out of bounds")

	beginRes, err := a.handleRPC(ctx, peerlink.MethodUploadBegin, json.RawMessage(`{"name":"a.txt","size":4}`))
	if err != nil {
		t.Fatalf("upload begin: %v", err)
	}
	uid := beginRes.(peerlink.UploadBeginRes).UploadID
	oversizeChunk, _ := json.Marshal(peerlink.UploadChunkReq{UploadID: uid, Data: make([]byte, peerlink.TransferChunkCap+1)})
	expectRPC(peerlink.MethodUploadChunk, string(oversizeChunk), peerlink.ErrCodeInvalidInput, "chunk exceeds limit")
	overflowDeclared, _ := json.Marshal(peerlink.UploadChunkReq{UploadID: uid, Data: []byte("12345")})
	expectRPC(peerlink.MethodUploadChunk, string(overflowDeclared), peerlink.ErrCodeInvalidInput, "exceeds declared size")
	// Overflow must delete the pending upload handle.
	commitMissing, _ := json.Marshal(peerlink.UploadCommitReq{UploadID: uid})
	expectRPC(peerlink.MethodUploadCommit, string(commitMissing), peerlink.ErrCodeNotFound, "unknown upload id")

	// Helpers: clampChunkLimit and clampByteRange.
	if clampChunkLimit(0) != peerlink.TransferChunkCap || clampChunkLimit(peerlink.TransferChunkCap+5) != peerlink.TransferChunkCap || clampChunkLimit(128) != 128 {
		t.Fatal("clampChunkLimit returned unexpected bound")
	}
	if s, e, ok := clampByteRange(-5, 99, 10); !ok || s != 0 || e != 9 {
		t.Fatalf("clampByteRange(-5, 99, 10) = (%d, %d, %v)", s, e, ok)
	}
	if _, _, ok := clampByteRange(10, 12, 10); ok {
		t.Fatal("clampByteRange accepted out-of-bounds start")
	}
}
