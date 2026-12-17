package app

import (
	"cmp"
	"context"
	"time"

	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/finder"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/service"
	"github.com/agentswitch-org/ax/internal/session"
)

func (a App) restoreSummaryFrom(cfg config.Config, sessions []session.Session, locators map[string]string, inv *mux.Inventory) finder.RestoreSummary {
	if a.mux == nil || !a.mux.Active() || inv == nil || inv.Scope == "" {
		return finder.RestoreSummary{}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	svc := service.New(service.Options{
		LoadConfig:    func() (config.Config, error) { return cfg, nil },
		Mux:           a.mux,
		IndexSessions: func(config.Config) []session.Session { return sessions },
	})
	plan, err := svc.PlanRestoreFrom(ctx, cfg, a.mux, sessions, locators, inv, service.RestoreOptions{
		ActiveMuxOnly:    true,
		IncludeSubagents: service.BoolPtr(true),
	})
	if err != nil {
		return finder.RestoreSummary{}
	}
	return toFinderRestoreSummary(plan)
}

func (a App) runPickerRestore(items []finder.RestoreItem) (int, int, error) {
	if len(items) == 0 {
		return 0, 0, nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	confirmed := make([]service.RestoreConfirmation, 0, len(items))
	for _, it := range items {
		action := service.RestoreActionKind(it.Action)
		if action == "" {
			if it.InPlace {
				action = service.RestoreInPlace
			} else {
				action = service.RestoreNewWindow
			}
		}
		confirmed = append(confirmed, service.RestoreConfirmation{
			SessionID: it.SessionID,
			Action:    action,
			Target: service.TargetLocation{
				Instance:  it.TargetLoc.Instance,
				SessionID: it.TargetLoc.SessionID,
				Session:   it.TargetLoc.Session,
				WindowID:  it.TargetLoc.WindowID,
				Window:    it.TargetLoc.Window,
			},
			PaneID:         it.PaneID,
			PaneIndex:      it.PaneIndex,
			Yolo:           it.Yolo,
			Subagent:       it.Subagent,
			PriorInstance:  it.PriorInstance,
			RemoteEndpoint: it.RemoteEndpoint,
		})
	}
	svc := service.New(service.Options{Mux: a.mux})
	res, err := svc.Restore(ctx, service.RestoreOptions{
		ActiveMuxOnly:    true,
		IncludeSubagents: service.BoolPtr(true),
		Confirmed:        confirmed,
	})
	return res.Restored, res.Failed, err
}

func (a App) dismissPickerRestore() error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	svc := service.New(service.Options{Mux: a.mux})
	return svc.DismissRestore(ctx)
}

func toFinderRestoreSummary(plan service.RestorePlan) finder.RestoreSummary {
	out := finder.RestoreSummary{
		Skipped: len(plan.Skipped),
	}
	if len(plan.Restorable) == 0 {
		return out
	}
	out.Items = make([]finder.RestoreItem, 0, len(plan.Restorable))
	for _, e := range plan.Restorable {
		out.Items = append(out.Items, finder.RestoreItem{
			SessionID:      e.SessionID,
			Harness:        e.Harness,
			Title:          cmp.Or(e.Title, e.SessionID),
			Target:         cmp.Or(e.Target.DisplayPath, e.Target.Session+" / "+e.Target.Window),
			TargetLoc:      e.Target.ToMux(),
			PaneID:         e.PaneID,
			PaneIndex:      e.PaneIndex,
			Action:         string(e.Action),
			Yolo:           e.Yolo,
			Subagent:       e.Subagent,
			Parent:         e.Parent,
			InPlace:        e.Action == service.RestoreInPlace,
			Inferred:       e.Confidence == service.RestoreInferred,
			PriorInstance:  e.PriorInstance,
			RemoteEndpoint: e.RemoteEndpoint,
			Reason:         e.Reason,
		})
	}
	return out
}
