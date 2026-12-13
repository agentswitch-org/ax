package session

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/meta"
)

func cacheEntryFromFile(h config.Harness, f transcriptFile) cacheEntry {
	return cacheEntry{
		UsageMTime:   f.usageMTime,
		UsageSize:    f.usageSize,
		UpdatesMTime: f.updatesMTime,
		UpdatesSize:  f.updatesSize,
		MTime:        f.info.ModTime().UnixNano(),
		Size:         f.info.Size(),
		ByteOffset:   f.byteOffset,
		HeadHash:     f.headHash,
		HasActivity:  f.hasActivity,
		UnknownCost:  f.unknownCost,
		LastMsgID:    f.lastMsgID,
		LastMsgTok:   f.lastMsgTok,
		Format:       h.Format,
		IDRe:         h.IDRe,
		Sess:         *f.sess,
	}
}

func TestIncrementalAppendMatchesColdParse(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())

	cases := []struct {
		name    string
		format  string
		file    string
		initial string
		appends []string
	}{
		{
			name:   "codex",
			format: "codex",
			file:   "rollout-2026-01-01T00-00-00-01900000-0000-7000-8000-000000000001.jsonl",
			initial: strings.Join([]string{
				`{"timestamp":"2026-01-01T00:00:00Z","type":"session_meta","payload":{"id":"01900000-0000-7000-8000-000000000001","cwd":"/tmp/work"}}`,
				`{"timestamp":"2026-01-01T00:00:01Z","type":"turn_context","payload":{"model":"gpt-5.4","effort":"high"}}`,
				`{"timestamp":"2026-01-01T00:00:02Z","type":"event_msg","payload":{"type":"user_message","message":"initial codex prompt"}}`,
				`{"timestamp":"2026-01-01T00:00:03Z","type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":100,"cached_input_tokens":20,"output_tokens":30},"last_token_usage":{"input_tokens":100,"cached_input_tokens":20,"output_tokens":30},"model_context_window":200000}}}`,
			}, "\n") + "\n",
			appends: []string{
				strings.Join([]string{
					`{"timestamp":"2026-01-01T00:01:00Z","type":"event_msg","payload":{"type":"user_message","message":"second turn"}}`,
					`{"timestamp":"2026-01-01T00:01:05Z","type":"event_msg","payload":{"type":"agent_message","message":"done"}}`,
					`{"timestamp":"2026-01-01T00:01:06Z","type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":260,"cached_input_tokens":80,"output_tokens":95},"last_token_usage":{"input_tokens":160,"cached_input_tokens":60,"output_tokens":65},"model_context_window":200000}}}`,
				}, "\n") + "\n",
				`{"timestamp":"2026-01-01T00:02:00Z","type":"event_msg","payload":{"type":"task_complete","turn_id":"t2"}}` + "\n",
			},
		},
		{
			name:   "claude-streaming-usage",
			format: "claude",
			file:   "claude-session-1.jsonl",
			initial: strings.Join([]string{
				`{"type":"user","sessionId":"claude-session-1","cwd":"/tmp/work","timestamp":"2026-01-01T00:00:00Z","message":{"role":"user","content":"first question"}}`,
				`{"type":"assistant","sessionId":"claude-session-1","timestamp":"2026-01-01T00:00:02Z","message":{"id":"msg_1","role":"assistant","model":"claude-sonnet-4-6","content":[{"type":"text","text":"working"}],"usage":{"input_tokens":100,"output_tokens":10,"cache_read_input_tokens":50,"cache_creation_input_tokens":20}}}`,
			}, "\n") + "\n",
			appends: []string{
				// Same message.id streams an updated output token count; incremental resume must replace msg_1's delta cleanly.
				`{"type":"assistant","sessionId":"claude-session-1","timestamp":"2026-01-01T00:00:05Z","message":{"id":"msg_1","role":"assistant","model":"claude-sonnet-4-6","stop_reason":"end_turn","content":[{"type":"text","text":"final answer"}],"usage":{"input_tokens":100,"output_tokens":45,"cache_read_input_tokens":50,"cache_creation_input_tokens":20}}}` + "\n",
				strings.Join([]string{
					`{"type":"user","sessionId":"claude-session-1","timestamp":"2026-01-01T00:01:00Z","message":{"role":"user","content":"follow up"}}`,
					`{"type":"assistant","sessionId":"claude-session-1","timestamp":"2026-01-01T00:01:04Z","message":{"id":"msg_2","role":"assistant","model":"claude-sonnet-4-6","stop_reason":"end_turn","content":[{"type":"text","text":"all done"}],"usage":{"input_tokens":120,"output_tokens":25,"cache_read_input_tokens":90,"cache_creation_input_tokens":0}}}`,
				}, "\n") + "\n",
			},
		},
		{
			name:   "pi",
			format: "pi",
			file:   "pi-session-1.jsonl",
			initial: strings.Join([]string{
				`{"type":"session","id":"pi-session-1","cwd":"/tmp/work","timestamp":"2026-01-01T00:00:00Z"}`,
				`{"type":"message","timestamp":"2026-01-01T00:00:01Z","message":{"role":"user","content":"fix tests"}}`,
				`{"type":"message","timestamp":"2026-01-01T00:00:05Z","message":{"role":"assistant","model":"gpt-5.4","stopReason":"stop","content":[{"type":"text","text":"ok"}],"usage":{"input":100,"output":20,"cacheRead":10,"cacheWrite":5,"cost":{"total":0.015}}}}`,
			}, "\n") + "\n",
			appends: []string{
				strings.Join([]string{
					`{"type":"message","timestamp":"2026-01-01T00:01:00Z","message":{"role":"user","content":"now refactor"}}`,
					`{"type":"message","timestamp":"2026-01-01T00:01:10Z","message":{"role":"assistant","model":"gpt-5.4","stopReason":"stop","content":[{"type":"text","text":"done"}],"usage":{"input":200,"output":40,"cacheRead":30,"cacheWrite":0,"cost":{"total":0.025}}}}`,
				}, "\n") + "\n",
			},
		},
		{
			name:   "antigravity",
			format: "antigravity",
			file:   "transcript.jsonl",
			initial: strings.Join([]string{
				`{"kind":"user","timestamp":"2026-01-01T00:00:00Z","content":"hello agy"}`,
				`{"kind":"assistant","timestamp":"2026-01-01T00:00:02Z","content":"hi there","model":"gemini-3.1-pro","usage":{"input_tokens":500,"output_tokens":40,"cache_read_tokens":100}}`,
			}, "\n") + "\n",
			appends: []string{
				strings.Join([]string{
					`{"kind":"user","timestamp":"2026-01-01T00:01:00Z","content":"second turn"}`,
					`{"kind":"assistant","timestamp":"2026-01-01T00:01:05Z","content":"complete","model":"gemini-3.1-pro","usage":{"input_tokens":800,"output_tokens":90,"cache_read_tokens":400}}`,
				}, "\n") + "\n",
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, tc.file)
			if err := os.WriteFile(path, []byte(tc.initial), 0644); err != nil {
				t.Fatal(err)
			}
			h := config.Harness{Name: tc.name, Format: tc.format, Glob: config.StringList{filepath.Join(dir, "*.jsonl")}}
			cache := map[string]cacheEntry{}

			first := readTranscript(h, path, cache)
			if first.sess == nil || first.cached {
				t.Fatalf("initial parse failed: %+v", first)
			}
			if first.byteOffset != int64(len(tc.initial)) || first.headHash == 0 {
				t.Fatalf("initial incremental metadata missing: offset=%d hash=%x", first.byteOffset, first.headHash)
			}
			cache[path] = cacheEntryFromFile(h, first)

			for step, chunk := range tc.appends {
				f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0644)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := f.WriteString(chunk); err != nil {
					f.Close()
					t.Fatal(err)
				}
				f.Close()
				mt := time.Now().Add(time.Duration(step+1) * time.Second)
				_ = os.Chtimes(path, mt, mt)

				inc := readTranscript(h, path, cache)
				if inc.sess == nil {
					t.Fatalf("step %d: incremental parse returned nil", step)
				}
				cold := readTranscript(h, path, map[string]cacheEntry{})
				if cold.sess == nil {
					t.Fatalf("step %d: cold parse returned nil", step)
				}
				if !reflect.DeepEqual(*inc.sess, *cold.sess) {
					t.Fatalf("step %d: incremental != cold:\ninc:  %+v\ncold: %+v", step, *inc.sess, *cold.sess)
				}
				cache[path] = cacheEntryFromFile(h, inc)
			}

			// Replacing file with different head bytes (even if larger) must fall back to a full re-parse.
			replacement := strings.Repeat(tc.initial, 3)
			replacement = strings.Replace(replacement, "/tmp/work", "/tmp/replaced-work-dir-longer", 1)
			if err := os.WriteFile(path, []byte(replacement), 0644); err != nil {
				t.Fatal(err)
			}
			mt := time.Now().Add(10 * time.Second)
			_ = os.Chtimes(path, mt, mt)

			inc := readTranscript(h, path, cache)
			cold := readTranscript(h, path, map[string]cacheEntry{})
			if inc.sess == nil || cold.sess == nil || !reflect.DeepEqual(*inc.sess, *cold.sess) {
				t.Fatalf("head-mismatch fallback != cold:\ninc:  %+v\ncold: %+v", inc.sess, cold.sess)
			}
		})
	}
}

func TestIndexClipsLongTitlesWithoutAffectingParseByFormat(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	dir := t.TempDir()
	longTitle := strings.Repeat("word ", 500) // 2500 chars
	path := filepath.Join(dir, "s1.jsonl")
	content := `{"type":"user","sessionId":"s1","cwd":"/tmp/work","timestamp":"2026-01-01T00:00:00Z","message":{"role":"user","content":"` + longTitle + `"}}` + "\n"
	if err := os.WriteFile(path, []byte(content), 0644); err != nil {
		t.Fatal(err)
	}

	raw := ParseByFormat("claude", path)
	if raw == nil || raw.Title != strings.TrimSpace(longTitle) {
		t.Fatalf("ParseByFormat should remain lossless, got len=%d", len(raw.Title))
	}

	cfg := config.Config{Harnesses: []config.Harness{{Name: "claude", Format: "claude", Glob: config.StringList{filepath.Join(dir, "*.jsonl")}}}}
	indexed := Index(cfg)
	if len(indexed) != 1 {
		t.Fatalf("expected 1 indexed session, got %d", len(indexed))
	}
	if len([]rune(indexed[0].Title)) > maxIndexedTitleRunes {
		t.Fatalf("indexed title exceeded %d runes: got %d", maxIndexedTitleRunes, len([]rune(indexed[0].Title)))
	}
}

func TestMetaLoadForIDsSkipsUnrequestedFiles(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	if err := meta.Save("keep-1", meta.Meta{Name: "kept"}); err != nil {
		t.Fatal(err)
	}
	if err := meta.Save("orphan-2", meta.Meta{Name: "orphan"}); err != nil {
		t.Fatal(err)
	}
	got := meta.LoadForIDs([]string{"keep-1", "missing-3"})
	if len(got) != 1 || got["keep-1"].Name != "kept" {
		t.Fatalf("LoadForIDs = %+v, want only keep-1", got)
	}
}
