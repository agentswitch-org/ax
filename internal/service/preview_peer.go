package service

import (
	"context"
	"fmt"
	"slices"

	"github.com/agentswitch-org/ax/internal/adopt"
	"github.com/agentswitch-org/ax/internal/config"
	hostreg "github.com/agentswitch-org/ax/internal/hosts"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/view"
)

// Direct picker peers are observations of configured SSH endpoints, not
// gateway aliases. Check both sides of the request; a name may be reused.
func previewConfig() (config.Config, error) {
	cfg, err := config.Load()
	if err == nil {
		cfg.Hosts = hostreg.Merge(cfg.Hosts)
	}
	return cfg, err
}

func samePreviewPeer(cfg config.Config, h config.Host) bool {
	current, ok := findConfiguredHost(cfg, h.Name)
	return ok && h.Name != "" && current == h
}

// ReadPeerPreview uses the same typed, identity-bearing response as /turns.
// A picker row is exact: even a valid launch alias requires a new observation.
func ReadPeerPreview(ctx context.Context, h config.Host, row session.Session) (Preview, error) {
	if row.Host == "" || row.Host != h.Name || !validPeerSessionID(row.ID) || row.NonAgent || row.LivePane != "" {
		return Preview{}, ErrInvalidInput
	}
	cfg, err := previewConfig()
	if err != nil {
		return Preview{}, err
	}
	if !samePreviewPeer(cfg, h) {
		return Preview{}, ErrNotFound
	}
	turns, _, resolved, err := peerTurnsResolved(ctx, cfg, h.Name, row.ID, 12, true)
	if err != nil {
		return Preview{}, err
	}
	fresh, err := previewConfig()
	if err != nil {
		return Preview{}, err
	}
	if resolved != "" || !samePreviewPeer(fresh, h) {
		return Preview{}, ErrNotFound
	}
	if adopt.IsNativeID(row.ID) {
		if len(turns) != 1 || turns[0].Role != "screen" {
			return Preview{}, ErrNotFound
		}
		return Preview{Kind: PreviewScreen, Text: turns[0].Text}, nil
	}
	if slices.ContainsFunc(turns, func(t session.Turn) bool { return t.Role == "screen" }) {
		return Preview{}, ErrNotFound
	}
	return Preview{Turns: turns}, nil
}

// SearchPeerTranscripts keeps successful hosts' hits on partial failure, but
// never applies a delayed answer to another endpoint with the same name.
func SearchPeerTranscripts(ctx context.Context, peers map[string]config.Host, statuses []view.HostStatus, query string) ([]SearchHit, error) {
	cfg, err := previewConfig()
	if err != nil {
		return nil, err
	}
	var eligible []config.Host
	var changed error
	for _, status := range statuses {
		if status.State != view.HostOnline {
			continue
		}
		h, ok := peers[status.Name]
		if !ok || h.Name != status.Name || !samePreviewPeer(cfg, h) {
			changed = fmt.Errorf("%w: peer %q changed", ErrNotFound, status.Name)
			continue
		}
		eligible = append(eligible, h)
	}
	if len(eligible) == 0 {
		return nil, changed
	}
	hits, _, err := peerSearch(ctx, eligible, query)
	fresh, cfgErr := previewConfig()
	if cfgErr != nil {
		return nil, cfgErr
	}
	for _, h := range eligible {
		if !samePreviewPeer(fresh, h) {
			hits = slices.DeleteFunc(hits, func(hit SearchHit) bool { return hit.Host == h.Name })
			changed = fmt.Errorf("%w: peer %q changed", ErrNotFound, h.Name)
		}
	}
	if err == nil {
		err = changed
	}
	return hits, err
}
