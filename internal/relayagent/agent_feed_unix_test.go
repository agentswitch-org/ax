//go:build darwin || linux

package relayagent_test

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/axdir"
	"github.com/agentswitch-org/ax/internal/broker"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/peerlink"
	"github.com/agentswitch-org/ax/internal/relayagent"
	"github.com/agentswitch-org/ax/internal/serve"
	"github.com/agentswitch-org/ax/internal/service"
	"github.com/agentswitch-org/ax/internal/testcmd"
	"github.com/agentswitch-org/ax/internal/wire"
)

const feedSession = "ses_bridge_test"

func init() {
	if len(os.Args) != 2 {
		return
	}
	var err error
	switch os.Args[1] {
	case "__ax_feed":
		err = service.ServeAgentFeed(context.Background(), os.Stdin, os.Stdout)
	case "__test_feed_writer":
		err = publishFixtureFeed()
	default:
		return
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	os.Exit(0)
}

// A real child of the supervisor, with the native PID marker and framed
// publication a managed OpenCode extension would supply. No installed agent.
func publishFixtureFeed() error {
	path := os.Getenv("AX_AGENT_FEED_SOCKET")
	marker := filepath.Join(axdir.State("opencode-tui"), strconv.Itoa(os.Getpid()))
	if err := axdir.WriteFileAtomic(marker, []byte(feedSession), 0600); err != nil {
		return err
	}
	data, err := json.Marshal(map[string]any{
		"Op": "publish", "ID": feedSession, "RunID": os.Getenv("AX_MANAGED_RUN_ID"),
		"Event": map[string]any{"Source": "opencode", "Seq": "1", "At": time.Now().UnixMilli(), "Phase": "working", "Text": "partial answer"},
	})
	if err != nil {
		return err
	}
	c, err := net.DialTimeout("unix", path, 2*time.Second)
	if err != nil {
		return err
	}
	// On Darwin a close before accept can revoke LOCAL_PEERPID. Publish
	// once and keep the descriptor alive until the supervisor finishes.
	_ = c.SetDeadline(time.Now().Add(3 * time.Second))
	if _, err = c.Write(append(binary.BigEndian.AppendUint32(nil, uint32(len(data))), data...)); err == nil {
		_, err = io.Copy(io.Discard, c)
	}
	c.Close()
	if err != nil {
		return err
	}
	if err := axdir.WriteFileAtomic("socket", []byte(path), 0600); err != nil {
		return err
	}
	// Keep only the native identity heartbeat fresh, not the publication.
	for now := range time.Tick(time.Second) {
		if err := os.Chtimes(marker, now, now); err != nil {
			return err
		}
	}
	return nil
}

func TestAgentFeedOwnerAndTransports(t *testing.T) {
	dir := t.TempDir()
	for _, key := range []string{"HOME", "XDG_STATE_HOME", "XDG_CONFIG_HOME", "XDG_CACHE_HOME"} {
		t.Setenv(key, dir)
	}
	t.Setenv("AX_CONFIG", filepath.Join(dir, "config.toml"))
	t.Setenv("AX_AGENT_FEED", "1")
	t.Setenv("GORACE", "atexit_sleep_ms=0")
	path, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	info, err := broker.Start(ctx, broker.Spec{
		ID: feedSession, Format: "opencode", Harness: "opencode", Dir: dir, Argv: []string{path, "__test_feed_writer"},
		Env: []string{"PATH=/usr/bin:/bin", "HOME=" + dir, "XDG_STATE_HOME=" + dir, "AX_AGENT_FEED=" + os.Getenv("AX_AGENT_FEED"), "GORACE=atexit_sleep_ms=0", testcmd.OwnSupervisors(t)},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer broker.Stop(context.Background(), feedSession, info.RunID)
	newService := func(cfg config.Config, local bool, fetch service.PeerReportFetcher) *service.Service {
		return service.New(service.Options{LocalOnly: local, Mux: mux.New("none"), FetchPeer: fetch,
			LoadConfig: func() (config.Config, error) { return cfg, nil }})
	}
	owner := newService(config.Config{Mux: "none", NodeID: axdir.LoadOrCreateNodeID("")}, true, nil)
	await := func(s *service.Service, key string) {
		t.Helper()
		for {
			v, ok, err := s.AgentFeed(ctx, key)
			if ok {
				if err != nil || v.SessionID != key || v.RunID != info.RunID || v.Text != "partial answer" || v.Revision != "1" {
					t.Fatalf("wrong feed for %s: %+v %v", key, v, err)
				}
				return
			}
			select {
			case <-ctx.Done():
				t.Fatalf("no feed for %s: %v", key, err)
			case <-time.After(20 * time.Millisecond):
			}
		}
	}
	// The child signals completion after EOF, not just after write. Verify
	// the first local read directly, independently of peer inventory startup.
	var socket []byte
	for {
		socket, err = os.ReadFile(filepath.Join(dir, "socket"))
		if !os.IsNotExist(err) {
			if err != nil {
				t.Fatal(err)
			}
			break
		}
		select {
		case <-ctx.Done():
			t.Fatal("fixture did not finish publishing")
		case <-time.After(10 * time.Millisecond):
		}
	}
	if v, ok, err := owner.AgentFeed(ctx, feedSession); !ok || err != nil || v.SessionID != feedSession || v.RunID != info.RunID || v.Text != "partial answer" || v.Revision != "1" {
		t.Fatalf("first read after publication: %+v, ok=%t err=%v", v, ok, err)
	}
	rep, err := owner.BuildLocalReport(ctx)
	if err != nil || rep.Capability == nil || !rep.Capability.AgentFeed || !rep.Capability.StageDraft ||
		len(rep.Sessions) != 1 || rep.Sessions[0].ManagedRunID != info.RunID {
		t.Fatalf("owner did not advertise the managed run: %+v, %v", rep, err)
	}
	if _, err := service.ReadLocalAgentFeed(ctx, peerlink.AgentFeedReq{SessionID: "other/" + feedSession, RunID: info.RunID}); err == nil {
		t.Fatal("connector accepted a forwarded key")
	}
	if res, err := service.ReadLocalAgentFeed(ctx, peerlink.AgentFeedReq{SessionID: feedSession, RunID: info.RunID, Revision: "1"}); err != nil || !res.Unchanged || res.Snapshot != nil {
		t.Fatal("unchanged snapshot retransmitted", res, err)
	}
	checkFeedMisses(t, owner, string(socket))

	ssh := filepath.Join(dir, "ssh")
	if err := os.WriteFile(ssh, []byte(`#!/bin/sh
while [ "$1" = -o ]; do shift 2; done
[ "$1" = owner ] || exit 2
echo start >> "$HOME/starts"
exec /bin/sh -c "exec $2"
`), 0700); err != nil {
		t.Fatal(err)
	}
	h := config.Host{Name: "owner", Transport: ssh + " owner", Ax: path}
	gateway := newService(config.Config{Mux: "none", NodeID: "gateway", Hosts: []config.Host{h}}, false, func(ctx context.Context, _ config.Host) (wire.Report, error) {
		return owner.BuildLocalReport(ctx)
	})
	await(gateway, "owner/"+feedSession)
	time.Sleep(200 * time.Millisecond) // cross the coalescing window
	await(gateway, "owner/"+feedSession)
	if starts, err := os.ReadFile(filepath.Join(dir, "starts")); err != nil || string(starts) != "start\n" {
		t.Fatalf("did not reuse SSH process: %q, %v", starts, err)
	}

	gateway = newService(config.Config{Mux: "none", NodeID: "gateway"}, false, nil)
	auth, err := serve.NewPeerAuthenticator("", map[string]string{"relay": "test-peer"})
	if err != nil {
		t.Fatal(err)
	}
	srv, err := serve.New(serve.Options{Service: gateway, Token: "test-gateway-0123456789abcdef", PeerAuth: auth})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(srv)
	defer ts.Close()
	a, err := relayagent.New(relayagent.Options{ServerURL: ts.URL, Name: "relay", Token: "test-peer", Service: owner, Log: io.Discard})
	if err != nil {
		t.Fatal(err)
	}
	rctx, disconnect := context.WithCancel(ctx)
	defer disconnect()
	done := make(chan error, 1)
	go func() { _, err := relayagent.RunOnceForTest(a, rctx); done <- err }()
	await(gateway, "relay/"+feedSession)
	disconnect()
	<-done
	for {
		_, ok, _ := gateway.AgentFeed(ctx, "relay/"+feedSession)
		if !ok {
			break
		}
		if ctx.Err() != nil {
			t.Fatal("lost connector kept serving a cached snapshot")
		}
		time.Sleep(10 * time.Millisecond)
	}
	await(owner, feedSession)
}

func checkFeedMisses(t *testing.T, owner *service.Service, socket string) {
	t.Helper()
	// A full broker scan would contact this unrelated supervisor.
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: filepath.Join(filepath.Dir(socket), strings.Repeat("b", 32)+".sock"), Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	for range 10 {
		if _, ok, err := owner.AgentFeed(t.Context(), "ses_stopped"); ok || err != nil {
			t.Fatal("stopped Session returned data", err)
		}
		if res, err := service.ReadLocalAgentFeed(t.Context(), peerlink.AgentFeedReq{SessionID: feedSession, RunID: strings.Repeat("a", 32)}); res.Snapshot != nil || err != nil {
			t.Fatal("replaced run returned data", err)
		}
	}
	listener.SetDeadline(time.Now().Add(20 * time.Millisecond))
	if c, err := listener.Accept(); err == nil {
		c.Close()
		t.Fatal("feed miss enumerated unrelated supervisors")
	}
}
