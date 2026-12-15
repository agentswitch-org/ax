package models

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/agentswitch-org/ax/internal/axdir"
)

//go:embed models.json
var embedded []byte

type Info struct {
	Context    int     `json:"context"`
	OutputLim  int     `json:"output_limit"`
	Input      float64 `json:"input"`
	Output     float64 `json:"output"`
	CacheRead  float64 `json:"cache_read"`
	CacheWrite float64 `json:"cache_write"`
}

type DB map[string]Info

func Load() DB {
	db := DB{}
	_ = json.Unmarshal(embedded, &db)
	var stateDB DB
	if axdir.ReadJSON(statePath(), &stateDB) == nil && len(stateDB) > 0 {
		maps.Copy(db, stateDB)
	}
	return db
}

// effortSuffixes are reasoning-effort tiers appended to base model IDs by
// harnesses such as Antigravity (e.g. "gemini-4-neon-xhigh").
var effortSuffixes = []string{"-minimal", "-low", "-medium", "-high", "-xhigh", "-max"}

// Lookup resolves model metadata by exact ID first, then falls back to
// stripping reasoning-effort suffixes and provider prefixes when the catalog
// indexes the base model.
func (db DB) Lookup(model string) (Info, bool) {
	if model == "" || len(db) == 0 {
		return Info{}, false
	}
	if info, ok := db[model]; ok {
		return info, true
	}
	if info, ok := db.lookupWithoutEffort(model); ok {
		return info, true
	}
	if i := strings.LastIndexByte(model, '/'); i >= 0 && i+1 < len(model) {
		short := model[i+1:]
		if info, ok := db[short]; ok {
			return info, true
		}
		if info, ok := db.lookupWithoutEffort(short); ok {
			return info, true
		}
	}
	return Info{}, false
}

func (db DB) lookupWithoutEffort(model string) (Info, bool) {
	for _, sfx := range effortSuffixes {
		if base, ok := strings.CutSuffix(model, sfx); ok && base != "" {
			if info, ok := db[base]; ok {
				return info, true
			}
		}
	}
	return Info{}, false
}

func statePath() string {
	return axdir.StatePath("models.json")
}

func Update() (int, error) {
	client := &http.Client{Timeout: 30 * time.Second}
	resp, err := client.Get("https://models.dev/api.json")
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return 0, fmt.Errorf("models.dev returned HTTP %d instead of the catalog", resp.StatusCode)
	}
	const maxCatalogBytes = 32 << 20
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxCatalogBytes+1))
	if err != nil {
		return 0, err
	}
	if len(body) > maxCatalogBytes {
		return 0, fmt.Errorf("models.dev response exceeded %d MiB limit", maxCatalogBytes>>20)
	}

	if !json.Valid(body) {
		ct := resp.Header.Get("Content-Type")
		return 0, fmt.Errorf("models.dev returned a non-JSON response (Content-Type %q); a proxy or captive portal may be intercepting the request", ct)
	}
	var raw map[string]struct {
		Models map[string]struct {
			Limit struct {
				Context int `json:"context"`
				Output  int `json:"output"`
			} `json:"limit"`
			Cost struct {
				Input      float64 `json:"input"`
				Output     float64 `json:"output"`
				CacheRead  float64 `json:"cache_read"`
				CacheWrite float64 `json:"cache_write"`
			} `json:"cost"`
		} `json:"models"`
	}
	if err := json.Unmarshal(body, &raw); err != nil {
		return 0, err
	}

	priority := []string{"anthropic", "openai", "google", "xai", "mistral",
		"deepseek", "cohere", "llama", "moonshotai", "minimax", "zhipuai",
		"zai", "stepfun", "alibaba", "perplexity", "nvidia"}
	db := DB{}
	for _, prov := range append(priority, slices.Sorted(maps.Keys(raw))...) {
		for mid, mv := range raw[prov].Models {
			if _, seen := db[mid]; seen {
				continue
			}
			db[mid] = Info{
				Context:    mv.Limit.Context,
				OutputLim:  mv.Limit.Output,
				Input:      mv.Cost.Input,
				Output:     mv.Cost.Output,
				CacheRead:  mv.Cost.CacheRead,
				CacheWrite: mv.Cost.CacheWrite,
			}
		}
	}

	if err := axdir.WriteJSON(statePath(), db); err != nil {
		return 0, err
	}
	return len(db), nil
}
