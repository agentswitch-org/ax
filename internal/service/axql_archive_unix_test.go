//go:build darwin || linux

package service

import (
	"errors"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/agentswitch-org/ax/internal/broker"
)

func archiveSupervisor(t testing.TB, dir, run, id string) *atomic.Int64 {
	t.Helper()
	return startFakeSupervisorSocket(t, dir, run, broker.Info{
		ID: id, RunID: run, Harness: "fixture", PID: os.Getpid(), Dir: t.TempDir(),
	}, "")
}

func TestAXQLUpdateSingleSupervisorSweep(t *testing.T) {
	svc, req := archiveFixture(t, 24)
	dir := testBrokerRuntimeDir(t)
	other := archiveSupervisor(t, dir, strings.Repeat("a", 32), "unrelated")
	prev, err := svc.AXQL(t.Context(), req, true)
	if err != nil || prev.Total != 24 || prev.Confirm == "" || other.Load() != 1 {
		t.Fatalf("preview: total=%d probes=%d err=%v", prev.Total, other.Load(), err)
	}
	req.Confirm = prev.Confirm
	owner := archiveSupervisor(t, dir, strings.Repeat("b", 32), "saved-001")
	_, err = svc.AXQL(t.Context(), req, true)
	ae, ok := AsAXQLError(err)
	if !errors.Is(err, ErrAXQLMutationRejected) || !ok || !slices.Equal(ae.Rejected, []string{"saved-001"}) || owner.Load() != 1 || other.Load() != 2 {
		t.Fatalf("confirmation: probes=%d,%d err=%v", owner.Load(), other.Load(), err)
	}
}

func BenchmarkAXQLArchivePreview(b *testing.B) {
	svc, req := archiveFixture(b, MaxAXQLUpdateRows)
	calls := archiveSupervisor(b, testBrokerRuntimeDir(b), strings.Repeat("c", 32), "unrelated")
	for b.Loop() {
		prev, err := svc.AXQL(b.Context(), req, true)
		if err != nil || prev.Total != MaxAXQLUpdateRows || prev.Confirm == "" {
			b.Fatalf("preview: total=%d err=%v", prev.Total, err)
		}
	}
	b.ReportMetric(float64(calls.Load())/float64(b.N), "probes/op")
}
