//go:build !windows

package serve

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestUnixTerminalDimensionZeroRulesPreserved(t *testing.T) {
	cases := []struct {
		raw  string
		want uint16
	}{
		{"", 120},
		{"0", 120},
		{"-5", 120},
		{"99999", 120},
		{"abc", 120},
		{"10", 20},
		{"20", 20},
		{"100", 100},
		{"500", 400},
	}
	for _, tc := range cases {
		req := httptest.NewRequest(http.MethodGet, "/terminal?cols="+tc.raw, nil)
		if got := parseUint16Param(req, "cols", 120, 20, 400); got != tc.want {
			t.Errorf("parseUint16Param(cols=%q) = %d, want %d", tc.raw, got, tc.want)
		}
	}
	// Rows zero also falls back to default (36), distinct from relay clamp (5).
	req := httptest.NewRequest(http.MethodGet, "/terminal?rows=0", nil)
	if got := parseUint16Param(req, "rows", 36, 5, 200); got != 36 {
		t.Fatalf("parseUint16Param(rows=0) = %d, want 36", got)
	}
	if got := parseRelayUint16Param(req, "rows", 36, 5, 200); got != 5 {
		t.Fatalf("parseRelayUint16Param(rows=0) = %d, want 5", got)
	}
}
