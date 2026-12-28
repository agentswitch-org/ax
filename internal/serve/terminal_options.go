package serve

import (
	"net/http"

	"github.com/agentswitch-org/ax/internal/service"
)

func sessionTerminalOptions(r *http.Request) service.TerminalOptions {
	q := r.URL.Query()
	return service.TerminalOptions{
		Location:   locationFromQuery(q),
		PaneID:     q.Get("pane_id"),
		Yolo:       queryBool(q, "yolo"),
		Args:       q.Get("args"),
		HideStatus: q.Get("status") == "off" || q.Get("hide_status") == "1",
		AttachOnly: queryBool(q, "attach_only"),
		Resume:     queryBool(q, "resume"),
		Managed:    queryBool(q, "managed"),
		RunID:      q.Get("managed_run_id"),
	}
}

func terminalRequiresLifecycle(opts service.TerminalOptions, plan service.TerminalPlan) bool {
	if opts.Resume || plan.Options.Resume || plan.NeedsTmuxResume {
		return true
	}
	if plan.Mode == "remote-ssh" && plan.RunID == "" {
		return true
	}
	if plan.Mode == "relay-pty" && plan.RunID == "" && !opts.AttachOnly && !plan.Options.AttachOnly {
		return true
	}
	return false
}

func terminalMeta(plan service.TerminalPlan, cols, rows uint16) map[string]any {
	meta := map[string]any{
		"type": "meta", "mode": plan.Mode, "label": plan.Label, "harness": plan.Harness, "target": plan.Target,
	}
	if plan.Mode == "relay-pty" || plan.RunID != "" {
		meta["cols"], meta["rows"] = cols, rows
	}
	if plan.RunID != "" {
		meta["managed"], meta["managed_run_id"], meta["resizable"] = true, plan.RunID, true
	}
	return meta
}
