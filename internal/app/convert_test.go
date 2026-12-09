package app

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/convert"
	"github.com/agentswitch-org/ax/internal/session"
)

func TestConvertPublishesDiscoverableNativeSession(t *testing.T) {
	home := isolate(t)
	source := filepath.Join(home, ".claude", "projects", "proj", "11111111-2222-4333-8444-555555555555.jsonl")
	if err := os.MkdirAll(filepath.Dir(source), 0700); err != nil {
		t.Fatal(err)
	}
	before := []byte(`{"type":"user","uuid":"a","timestamp":"2026-01-02T03:04:05Z","message":{"role":"user","content":"Continue"}}
{"type":"assistant","uuid":"b","parentUuid":"a","timestamp":"2026-01-02T03:04:06Z","message":{"role":"assistant","content":[{"type":"text","text":"Native conversation history"}]}}
`)
	err := os.WriteFile(source, before, 0600)
	if err != nil {
		t.Fatal(err)
	}
	output := captureStdout(t, func() { App{}.Convert([]string{"--to", "pi", "11111111", "--dir", home, "--json"}) })
	var report convert.Result
	if err := json.Unmarshal([]byte(output), &report); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	var found *session.Session
	for _, s := range session.Index(cfg) {
		if s.ID == report.ID {
			found = &s
		}
	}
	if found == nil || found.Harness != "pi" || found.Dir != home || found.File != report.Path || found.HasCost {
		t.Fatalf("converted discovery: %+v; report %+v", found, report)
	}
	history, err := convert.Load("pi", *found)
	if err != nil || len(history.Messages) != 2 || history.Messages[1].Parts[0].Text != "Native conversation history" {
		t.Fatalf("native history: %+v %v", history.Messages, err)
	}
	after, err := os.ReadFile(source)
	if err != nil || !bytes.Equal(before, after) {
		t.Fatalf("source modified: %v", err)
	}
}
