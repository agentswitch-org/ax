package models

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"slices"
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
	var db DB
	if axdir.ReadJSON(statePath(), &db) == nil && len(db) > 0 {
		return db
	}
	db = nil
	json.Unmarshal(embedded, &db)
	if db == nil {
		db = DB{}
	}
	return db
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
