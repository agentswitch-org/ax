//go:build unix

package finder

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/service"
	"github.com/agentswitch-org/ax/internal/view"
	"github.com/agentswitch-org/ax/internal/wire"
	"github.com/creack/pty"
)

func TestAXQLHostsPickerPTY(t *testing.T) {
	p := newAXQLFixture(t, nil, nil).picker
	svc := newPickerScopeService(nil, true, nil)
	p.AXQL = func(ctx context.Context, req service.AXQLRequest, write bool) (service.AXQLResponse, error) {
		req.OwnerHistory = true
		return svc.AXQL(ctx, req, write)
	}
	if err := service.RecordHostReport(config.Config{NodeID: "here"}, config.Host{Name: "old"}, wire.Report{SchemaVersion: wire.SchemaVersion, NodeID: "removed-node"}, time.Unix(1700000000, 0)); err != nil {
		t.Fatal(err)
	}
	p.axqlPageSize = 10
	master, slave, err := pty.Open()
	if err != nil {
		t.Fatal(err)
	}
	defer master.Close()
	defer slave.Close()
	old, err := makeRawInput(slave)
	if err != nil {
		t.Fatal(err)
	}
	defer restoreInput(slave, old)
	stop, done := make(chan struct{}), make(chan struct{})
	cancel, err := startInputReader(slave, p.sc.events, stop, done)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { close(stop); cancel() }()
	p.axqlLastQuery = "SELECT * FROM hosts;"
	closed := make(chan struct{})
	go func() {
		defer close(closed)
		_ = p.runEventLoop(nil, func(Choice) error { return nil })
	}()
	if _, err := master.WriteString(";"); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for !bracketedPasteMode.Load() && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if _, err := master.WriteString("\x1b[13;2u"); err != nil {
		t.Fatal(err)
	}
	deadline = time.Now().Add(3 * time.Second)
	var frame string
	for time.Now().Before(deadline) {
		data, _ := os.ReadFile(p.sc.out.Name())
		plain := view.StripANSI(string(data))
		if strings.Contains(plain, "first_seen") && strings.Contains(plain, "disconnected") && strings.Contains(plain, "never_seen") {
			frame = plain
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if _, err := master.WriteString("\x1bq"); err != nil {
		t.Fatal(err)
	}
	select {
	case <-closed:
	case <-time.After(3 * time.Second):
		t.Fatal("host inline workspace did not exit")
	}
	for _, s := range []string{"first_seen", "last_seen", "old", "disconnected", "never_seen", "online", "local"} {
		if !strings.Contains(frame, s) {
			t.Fatalf("missing %s:\n%s", s, frame)
		}
	}
	if p.axqlFilter.active {
		t.Fatal("hosts became a Sessions filter")
	}
	p.hostFilter = "west"
	openInlineAXQL(p, "SELECT name,status,first_seen,last_seen FROM hosts ORDER BY last_seen DESC;")
	p.runAXQLQuery()
	resp, ok := p.axql.currentResp()
	if !ok || resp.Total != 1 || resp.Rows[0][0] != "west" || resp.Rows[0][1] != "never_seen" || p.applyAXQLFilterFromResults() {
		t.Fatalf("named host: %+v %s", resp, p.axql.errText)
	}
}
