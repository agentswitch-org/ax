//go:build !windows

package relayagent

import (
	"errors"
	"testing"

	"github.com/agentswitch-org/ax/internal/peerlink"
	"github.com/agentswitch-org/ax/internal/service"
)

func TestValidateRelayTerminalPlan(t *testing.T) {
	const canonicalID = "01777e1e-f0e0-468d-a115-111111811199"
	const liveRun = "run-live-1"

	cases := []struct {
		name             string
		req              peerlink.PTYOpenReq
		plan             service.TerminalPlan
		managedAvailable bool
		wantErr          error
	}{
		{
			name:             "unpinned_request_against_managed_run",
			req:              peerlink.PTYOpenReq{SessionID: canonicalID, AttachOnly: true},
			plan:             service.TerminalPlan{Mode: service.ManagedTerminalMode, SessionID: canonicalID, RunID: liveRun},
			managedAvailable: true,
			wantErr:          errRelayManagedPin,
		},
		{
			name:             "unpinned_prefix_against_managed_run",
			req:              peerlink.PTYOpenReq{SessionID: canonicalID[:8]},
			plan:             service.TerminalPlan{Mode: service.ManagedTerminalMode, SessionID: canonicalID, RunID: liveRun},
			managedAvailable: true,
			wantErr:          errRelayManagedPin,
		},
		{
			name:             "pinned_run_with_noncanonical_padded_id",
			req:              peerlink.PTYOpenReq{SessionID: " " + canonicalID + " ", RunID: liveRun, AttachOnly: true},
			plan:             service.TerminalPlan{Mode: service.ManagedTerminalMode, SessionID: canonicalID, RunID: liveRun},
			managedAvailable: true,
			wantErr:          errRelayManagedPin,
		},
		{
			name:             "stale_run_id_against_replacement_managed_run",
			req:              peerlink.PTYOpenReq{SessionID: canonicalID, RunID: "run-stale", AttachOnly: true},
			plan:             service.TerminalPlan{Mode: service.ManagedTerminalMode, SessionID: canonicalID, RunID: liveRun},
			managedAvailable: true,
			wantErr:          errRelayManagedPin,
		},
		{
			name:             "unpinned_deferred_tmux_resume_blocked_when_managed_available",
			req:              peerlink.PTYOpenReq{SessionID: canonicalID},
			plan:             service.TerminalPlan{Mode: "tmux-viewer", NeedsTmuxResume: true, SessionID: canonicalID},
			managedAvailable: true,
			wantErr:          errRelayManagedPin,
		},
		{
			name:             "unpinned_deferred_tmux_resume_allowed_when_no_managed_broker",
			req:              peerlink.PTYOpenReq{SessionID: canonicalID},
			plan:             service.TerminalPlan{Mode: "tmux-viewer", NeedsTmuxResume: true, SessionID: canonicalID},
			managedAvailable: false,
			wantErr:          nil,
		},
		{
			name:             "pinned_run_against_unmanaged_plan_rejected",
			req:              peerlink.PTYOpenReq{SessionID: canonicalID, RunID: liveRun, AttachOnly: true},
			plan:             service.TerminalPlan{Mode: "tmux-viewer", SessionID: canonicalID},
			managedAvailable: true,
			wantErr:          errRelayManagedPin,
		},
		{
			name:             "exact_canonical_id_and_run_id_allowed",
			req:              peerlink.PTYOpenReq{SessionID: canonicalID, RunID: liveRun, AttachOnly: true},
			plan:             service.TerminalPlan{Mode: service.ManagedTerminalMode, SessionID: canonicalID, RunID: liveRun},
			managedAvailable: true,
			wantErr:          nil,
		},
		{
			name:             "legacy_unmanaged_tmux_viewer_allowed",
			req:              peerlink.PTYOpenReq{SessionID: canonicalID, AttachOnly: true},
			plan:             service.TerminalPlan{Mode: "tmux-viewer", SessionID: canonicalID},
			managedAvailable: true,
			wantErr:          nil,
		},
		{
			name:             "legacy_unmanaged_herdr_attach_allowed",
			req:              peerlink.PTYOpenReq{SessionID: canonicalID, AttachOnly: true},
			plan:             service.TerminalPlan{Mode: "herdr-attach", SessionID: canonicalID},
			managedAvailable: true,
			wantErr:          nil,
		},
		{
			name:             "legacy_unmanaged_rex_terminal_allowed",
			req:              peerlink.PTYOpenReq{SessionID: canonicalID, AttachOnly: true},
			plan:             service.TerminalPlan{Mode: service.RexTerminalMode, SessionID: canonicalID},
			managedAvailable: true,
			wantErr:          nil,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := validateRelayTerminalPlan(tc.req, tc.plan, tc.managedAvailable)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("validateRelayTerminalPlan() = %v, want %v", err, tc.wantErr)
			}
		})
	}
}
