package caller

import (
	"strings"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/broker"
	"github.com/agentswitch-org/ax/internal/messageorigin"
)

func TestVerifiedOriginStdioHTTPAndSpoofedEnv(t *testing.T) {
	ctx := t.Context()

	// Structured MCP and ACP stdio bridges verify as automation.
	if vo := MessageOrigin(Stdio(ctx, "mcp")); !vo.Verified || vo.Origin != messageorigin.OriginAutomation || vo.SenderSessionID != "" {
		t.Fatalf("Stdio(mcp) = %+v, want automation", vo)
	}
	if vo := MessageOrigin(Stdio(ctx, "acp")); !vo.Verified || vo.Origin != messageorigin.OriginAutomation || vo.SenderSessionID != "" {
		t.Fatalf("Stdio(acp) = %+v, want automation", vo)
	}
	if vo := MessageOrigin(Stdio(ctx, "other")); !vo.Verified || vo.Origin != "" {
		t.Fatalf("Stdio(other) = %+v, want empty origin", vo)
	}

	// HTTP must never trust X-AX-Web-Client installation header for origin attribution.
	for _, hdr := range []string{"", "0123456789abcdef0123456789abcdef", "human", "agent"} {
		vo := MessageOrigin(HTTP(ctx, hdr))
		if !vo.Verified || vo.Origin != "" || vo.SenderSessionID != "" {
			t.Fatalf("HTTP(%q) = %+v, want empty/conservative origin", hdr, vo)
		}
	}

	// Remote wire refs must never verify as local human, agent, or automation.
	for _, ref := range []string{
		"mcp." + strings.Repeat("a", 32),
		"web." + strings.Repeat("b", 32),
		"cli." + strings.Repeat("c", 32),
		"http." + strings.Repeat("d", 32),
	} {
		for _, via := range []string{"relay", "ssh"} {
			if vo := MessageOrigin(Remote(ctx, ref, via)); !vo.Verified || vo.Origin != "" || vo.SenderSessionID != "" {
				t.Fatalf("Remote(%q, %q) = %+v, want empty origin", ref, via, vo)
			}
		}
	}

	// Spoofing AX_ORIGIN_CLIENT=mcp.<hex> or AX_SESSION_ID on CLI must never forge automation or agent.
	t.Setenv(Env, "mcp."+strings.Repeat("a", 32))
	t.Setenv("AX_SESSION_ID", "spoofed-session")
	t.Setenv("AX_MANAGED_RUN_ID", strings.Repeat("1", 32))
	withFakeAncestry(t, []int{400}, nil, func(int) time.Time { return time.Now() })
	if vo := MessageOrigin(CLI(ctx)); !vo.Verified || vo.Origin != "" || vo.SenderSessionID != "" {
		t.Fatalf("CLI with spoofed AX_ORIGIN_CLIENT = %+v, want empty origin", vo)
	}
	if vo := MessageOrigin(CLISend(ctx)); !vo.Verified || vo.Origin != "" || vo.SenderSessionID != "" {
		t.Fatalf("CLISend with spoofed env and no ancestor run = %+v, want empty origin", vo)
	}
}

func TestCLISendVerifiedAncestryAndFailClosedCases(t *testing.T) {
	t.Setenv(Env, "")
	ctx := t.Context()
	started := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	runA := strings.Repeat("a", 32)
	runB := strings.Repeat("b", 32)

	t.Run("verified single managed ancestor", func(t *testing.T) {
		t.Setenv("AX_SESSION_ID", "stale-before-new")
		withFakeAncestry(t, []int{200, 100}, []broker.Info{
			{ID: "sess-real", RunID: runA, Harness: "claude", Format: "claude", PID: 100, Started: started},
		}, func(pid int) time.Time {
			if pid == 100 {
				return started.Add(-50 * time.Millisecond)
			}
			return time.Time{}
		})
		vo := MessageOrigin(CLISend(ctx))
		if !vo.Verified || vo.Origin != messageorigin.OriginAgent || vo.SenderSessionID != "sess-real" {
			t.Fatalf("CLISend = %+v, want agent/sess-real", vo)
		}
	})

	t.Run("spoofed AX_SESSION_ID with unrelated live run", func(t *testing.T) {
		t.Setenv("AX_SESSION_ID", "sess-victim")
		withFakeAncestry(t, []int{300, 200}, []broker.Info{
			{ID: "sess-victim", RunID: runA, Harness: "claude", PID: 999, Started: started},
		}, func(int) time.Time { return started })
		if vo := MessageOrigin(CLISend(ctx)); vo.Origin != "" || vo.SenderSessionID != "" {
			t.Fatalf("unrelated live run attributed agent: %+v", vo)
		}
	})

	t.Run("ssh inbound env blocks local ancestor attribution", func(t *testing.T) {
		t.Setenv(Env, "ssh:cli."+strings.Repeat("a", 32))
		withFakeAncestry(t, []int{100}, []broker.Info{
			{ID: "sess-real", RunID: runA, Harness: "claude", PID: 100, Started: started},
		}, func(int) time.Time { return started })
		if vo := MessageOrigin(CLISend(ctx)); vo.Origin != "" || vo.SenderSessionID != "" {
			t.Fatalf("ssh inbound attributed local agent: %+v", vo)
		}
	})

	t.Run("identity gap fails closed", func(t *testing.T) {
		withFakeAncestry(t, []int{100}, []broker.Info{
			{ID: "", RunID: runA, Harness: "pi", Format: "pi", PID: 100, Started: started},
		}, func(int) time.Time { return started })
		if vo := MessageOrigin(CLISend(ctx)); vo.Origin != "" {
			t.Fatalf("identity gap attributed: %+v", vo)
		}
	})

	t.Run("provisional unverified pi or omp fails closed", func(t *testing.T) {
		withFakeAncestry(t, []int{100}, []broker.Info{
			{ID: "launch-alias", RunID: runA, Harness: "pi", Format: "pi", PID: 100, Started: started, NativeVerified: false},
		}, func(int) time.Time { return started })
		if vo := MessageOrigin(CLISend(ctx)); vo.Origin != "" {
			t.Fatalf("provisional unverified pi attributed: %+v", vo)
		}
		withFakeAncestry(t, []int{100}, []broker.Info{
			{ID: "verified-pi", RunID: runA, Harness: "pi", Format: "pi", PID: 100, Started: started, NativeVerified: true},
		}, func(int) time.Time { return started })
		if vo := MessageOrigin(CLISend(ctx)); vo.Origin != messageorigin.OriginAgent || vo.SenderSessionID != "verified-pi" {
			t.Fatalf("verified pi = %+v, want agent/verified-pi", vo)
		}
	})

	t.Run("ambiguous nested managed ancestors fail closed", func(t *testing.T) {
		withFakeAncestry(t, []int{200, 100}, []broker.Info{
			{ID: "sess-outer", RunID: runA, Harness: "claude", PID: 100, Started: started},
			{ID: "sess-inner", RunID: runB, Harness: "claude", PID: 200, Started: started},
		}, func(int) time.Time { return started })
		if vo := MessageOrigin(CLISend(ctx)); vo.Origin != "" {
			t.Fatalf("ambiguous nested ancestors attributed: %+v", vo)
		}
	})

	t.Run("reused PID or unreadable start time fails closed", func(t *testing.T) {
		withFakeAncestry(t, []int{100}, []broker.Info{
			{ID: "sess-reused", RunID: runA, Harness: "claude", PID: 100, Started: started},
		}, func(int) time.Time { return started.Add(10 * time.Second) })
		if vo := MessageOrigin(CLISend(ctx)); vo.Origin != "" {
			t.Fatalf("reused PID attributed: %+v", vo)
		}
		withFakeAncestry(t, []int{100}, []broker.Info{
			{ID: "sess-unreadable", RunID: runA, Harness: "claude", PID: 100, Started: started},
		}, func(int) time.Time { return time.Time{} })
		if vo := MessageOrigin(CLISend(ctx)); vo.Origin != "" {
			t.Fatalf("unreadable process start attributed: %+v", vo)
		}
	})

	t.Run("synthetic pane or proc ID rejected", func(t *testing.T) {
		withFakeAncestry(t, []int{100}, []broker.Info{
			{ID: "pane-1234", RunID: runA, Harness: "claude", PID: 100, Started: started},
		}, func(int) time.Time { return started })
		if vo := MessageOrigin(CLISend(ctx)); vo.Origin != "" {
			t.Fatalf("synthetic pane ID attributed: %+v", vo)
		}
	})
}

func withFakeAncestry(t *testing.T, ancestors []int, runs []broker.Info, startFn func(int) time.Time) {
	t.Helper()
	origAnc, origRuns, origStart := callerAncestorsFn, ancestorRunsFn, processStartedAtFn
	callerAncestorsFn = func() []int { return ancestors }
	ancestorRunsFn = func([]int) []broker.Info { return runs }
	processStartedAtFn = startFn
	t.Cleanup(func() {
		callerAncestorsFn, ancestorRunsFn, processStartedAtFn = origAnc, origRuns, origStart
	})
}
