package peerlink

import (
	"encoding/json"
	"slices"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/wire"
)

func TestRemoteLocationAndAXQLWireRoundTrip(t *testing.T) {
	capIn := wire.Capability{
		AxVersion:       "1.2.3",
		WireVersion:     wire.SchemaVersion,
		RemoteLocations: true,
		RemoteAXQL:      true,
		AXQLSchema:      wire.AXQLSchemaVersion,
		PeerScopes:      []string{"read", "location:write", "batch:write"},
	}
	rawCap, err := json.Marshal(capIn)
	if err != nil {
		t.Fatalf("marshal capability: %v", err)
	}
	var capOut wire.Capability
	if err := json.Unmarshal(rawCap, &capOut); err != nil {
		t.Fatalf("unmarshal capability: %v", err)
	}
	if !capOut.RemoteLocations || !capOut.RemoteAXQL || capOut.AXQLSchema != wire.AXQLSchemaVersion || !slices.Equal(capOut.PeerScopes, capIn.PeerScopes) {
		t.Fatalf("capability mismatch: got %+v, want %+v", capOut, capIn)
	}

	locReq := LocationReq{
		Location: TargetLocation{Instance: "tmux::1", SessionID: "$1", WindowID: "@2"},
		Dest:     TargetLocation{Instance: "tmux::1", SessionID: "$2"},
		Mux:      "tmux",
		Verb:     "move",
		Value:    "",
	}
	rawLoc, err := json.Marshal(locReq)
	if err != nil {
		t.Fatalf("marshal LocationReq: %v", err)
	}
	var locOut LocationReq
	if err := json.Unmarshal(rawLoc, &locOut); err != nil {
		t.Fatalf("unmarshal LocationReq: %v", err)
	}
	if locOut != locReq {
		t.Fatalf("LocationReq mismatch: got %+v, want %+v", locOut, locReq)
	}

	now := time.Date(2026, 12, 28, 1, 2, 3, 456000000, time.UTC)
	const bigInt = int64(9007199254740993) // > 2^53 to verify json.Number fidelity
	axqlResIn := AXQLRes{
		Response: &AXQLResponse{
			Kind:            "update",
			Entity:          "sessions",
			Host:            "box",
			Columns:         []string{"id", "tokens"},
			ColumnTypes:     []string{"string", "int"},
			Rows:            [][]any{{"s1", bigInt}},
			Keys:            []string{"s1"},
			Total:           1,
			RequiresConfirm: true,
			Confirm:         "axqlu1.token",
			Action:          "metadata",
			Unchanged:       2,
			SnapshotAt:      now,
			ExpiresAt:       now.Add(2 * time.Minute),
		},
	}
	rawRes, err := json.Marshal(axqlResIn)
	if err != nil {
		t.Fatalf("marshal AXQLRes: %v", err)
	}
	var axqlResOut AXQLRes
	if err := json.Unmarshal(rawRes, &axqlResOut); err != nil {
		t.Fatalf("unmarshal AXQLRes: %v", err)
	}
	if axqlResOut.Response == nil || axqlResOut.Error != nil {
		t.Fatalf("unexpected AXQLRes: %+v", axqlResOut)
	}
	num, ok := axqlResOut.Response.Rows[0][1].(json.Number)
	if !ok {
		t.Fatalf("expected json.Number for int cell, got %T (%v)", axqlResOut.Response.Rows[0][1], axqlResOut.Response.Rows[0][1])
	}
	gotInt, err := num.Int64()
	if err != nil || gotInt != bigInt {
		t.Fatalf("got int64 %d (err=%v), want %d", gotInt, err, bigInt)
	}
	if axqlResOut.Response.Host != "box" || axqlResOut.Response.Unchanged != 2 || !axqlResOut.Response.SnapshotAt.Equal(now) {
		t.Fatalf("AXQLResponse metadata mismatch: %+v", axqlResOut.Response)
	}

	errResIn := AXQLRes{
		Error: &AXQLErrPayload{
			Category:   "axql_partial",
			HTTPStatus: 409,
			Message:    "partial failure",
			Diagnostics: []AXQLDiagnostic{{
				Kind:    "semantic",
				Code:    "ERR_TEST",
				Message: "bad",
				Start:   1,
				End:     4,
				Hint:    "fix",
			}},
			Rejected: []string{"s2"},
			Applied:  1,
			Failed:   []string{"s3"},
		},
	}
	rawErr, err := json.Marshal(errResIn)
	if err != nil {
		t.Fatalf("marshal AXQLRes error: %v", err)
	}
	var errResOut AXQLRes
	if err := json.Unmarshal(rawErr, &errResOut); err != nil {
		t.Fatalf("unmarshal AXQLRes error: %v", err)
	}
	if errResOut.Error == nil || errResOut.Error.Category != "axql_partial" || errResOut.Error.HTTPStatus != 409 ||
		errResOut.Error.Applied != 1 || !slices.Equal(errResOut.Error.Rejected, []string{"s2"}) ||
		!slices.Equal(errResOut.Error.Failed, []string{"s3"}) || len(errResOut.Error.Diagnostics) != 1 {
		t.Fatalf("AXQLErrPayload mismatch: %+v", errResOut.Error)
	}

	if MethodLocation != "location" || MethodAXQL != "axql.v2" || ErrCodeForbidden != "forbidden" {
		t.Fatalf("unexpected protocol constants: location=%q axql=%q forbidden=%q", MethodLocation, MethodAXQL, ErrCodeForbidden)
	}
}
