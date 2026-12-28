//go:build darwin || linux

package service

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/wire"
)

func TestAgentFeedSSHRejectsDowngradeAndWrongNode(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("XDG_STATE_HOME", dir)
	path := filepath.Join(dir, "ssh")
	if err := os.WriteFile(path, []byte(`#!/bin/sh
echo start >> "$HOME/starts"
echo 'AX-FEED-1 other-node'
if read -r request; then echo "$request" >> "$HOME/requests"; fi
`), 0700); err != nil {
		t.Fatal(err)
	}
	h := config.Host{Name: "box", Transport: path + " box"}
	s := New(Options{Mux: mux.New("none"), LoadConfig: func() (config.Config, error) {
		return config.Config{NodeID: "gateway", Hosts: []config.Host{h}}, nil
	}})
	p := &peerSnapshot{ownerKind: "ssh", ownerTarget: sshTargetKey(h)}
	s.peers.entries[h.Name] = p
	rep := feedReport("box-node", "first")
	applyPeerReportLocked(p, h.Name, rep, nil, time.Now())
	rep.Capability = nil
	applyPeerReportLocked(p, h.Name, rep, nil, time.Now())
	for range 10 {
		if _, ok, err := s.AgentFeed(t.Context(), "box/same"); err != nil || ok {
			t.Fatal("legacy SSH host must have no feed", err)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "starts")); !os.IsNotExist(err) {
		t.Fatal("invoked a method on a downgraded SSH host")
	}
	applyPeerReportLocked(p, h.Name, feedReport("box-node", "first"), nil, time.Now())
	for range 10 {
		if _, ok, err := s.AgentFeed(t.Context(), "box/same"); err == nil || ok {
			t.Fatal("unverified SSH node accepted")
		}
	}
	if b, err := os.ReadFile(filepath.Join(dir, "starts")); err != nil || string(b) != "start\n" {
		t.Fatalf("failure backoff: %q %v", b, err)
	}
	if _, err := os.Stat(filepath.Join(dir, "requests")); !os.IsNotExist(err) {
		t.Fatal("sent identity to wrong host")
	}
}

func TestAgentFeedSSHLostPipe(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("XDG_STATE_HOME", dir)
	path := filepath.Join(dir, "ssh")
	if err := os.WriteFile(path, []byte(`#!/bin/sh
echo start >> "$HOME/starts"
echo 'AX-FEED-1 box-node'
read -r request || exit 1
echo '{"snapshot":{"session_id":"same","run_id":"first","time":"2026-01-01T00:00:00Z","revision":"1","phase":"working","text":"first"}}'
`), 0700); err != nil {
		t.Fatal(err)
	}
	h := config.Host{Name: "box", Transport: path + " box"}
	s := New(Options{Mux: mux.New("none"), LoadConfig: func() (config.Config, error) {
		return config.Config{NodeID: "gateway", Hosts: []config.Host{h}}, nil
	}, FetchPeer: func(context.Context, config.Host) (wire.Report, error) { return feedReport("box-node", "first"), nil }})
	if !s.refreshPeerNow(t.Context(), h) {
		t.Fatal("missing inventory")
	}
	v, ok, err := s.AgentFeed(t.Context(), "box/same")
	if !ok || err != nil || v.Text != "first" {
		t.Fatal(v, err)
	}
	time.Sleep(feedReuse + 10*time.Millisecond)
	for range 10 {
		if v, ok, err := s.AgentFeed(t.Context(), "box/same"); ok || err == nil || v.Text != "" {
			t.Fatal("stale SSH snapshot", v, err)
		}
	}
	if b, err := os.ReadFile(filepath.Join(dir, "starts")); err != nil || strings.Count(string(b), "start") != 1 {
		t.Fatalf("opened SSH per tick after disconnect: %q %v", b, err)
	}
}
