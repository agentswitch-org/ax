package app

import (
	"cmp"
	"context"
	"fmt"
	"time"

	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/finder"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/service"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/view"
	"github.com/agentswitch-org/ax/internal/wire"
)

func (a App) restoreSummaryFrom(cfg config.Config, sessions []session.Session, locators map[string]string, inv *mux.Inventory) finder.RestoreSummary {
	return a.restoreSummaryFromFed(nil, cfg, sessions, locators, inv)
}

func (a App) restoreSummaryFromFed(fed *federation, cfg config.Config, sessions []session.Session, locators map[string]string, inv *mux.Inventory) finder.RestoreSummary {
	if a.mux == nil || !a.mux.Active() || inv == nil || inv.Scope == "" {
		return finder.RestoreSummary{}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	var verified map[string]bool
	if fed != nil {
		_, _, hosts := fed.snapshot(0)
		for _, h := range hosts {
			if h.State == view.HostOnline {
				if verified == nil {
					verified = map[string]bool{}
				}
				verified[h.Name] = true
			}
		}
	}
	agentSessions := make([]session.Session, 0, len(sessions))
	for _, s := range sessions {
		if !s.NonAgent {
			agentSessions = append(agentSessions, s)
		}
	}
	svc := service.New(service.Options{
		LoadConfig:    func() (config.Config, error) { return cfg, nil },
		Mux:           a.mux,
		IndexSessions: func(config.Config) []session.Session { return agentSessions },
	})
	plan, err := svc.PlanRestoreFrom(ctx, cfg, a.mux, agentSessions, locators, inv, service.RestoreOptions{
		ActiveMuxOnly:       true,
		IncludeSubagents:    service.BoolPtr(true),
		VerifiedRemoteHosts: verified,
		SkipRemoteRefresh:   true,
	})
	if err != nil {
		return finder.RestoreSummary{}
	}
	return toFinderRestoreSummary(plan)
}

func appPeerReportFetcher() service.PeerReportFetcher {
	if fetchHostFn == nil {
		return nil
	}
	fetch := fetchHostFn
	return func(_ context.Context, h config.Host) (wire.Report, error) {
		ss, rt, st := fetch(h)
		if st != view.HostOnline {
			return wire.Report{}, fmt.Errorf("host %s: %s", h.Name, st)
		}
		rep := wire.Report{
			SchemaVersion: wire.SchemaVersion,
			Hostname:      h.Name,
			Sessions:      make([]wire.Session, 0, len(ss)),
		}
		for _, s := range ss {
			ws := wire.Session{Details: s.Details, Format: s.Format}
			if r, ok := rt[session.Key(s)]; ok {
				ws.Runtime = r
			}
			rep.Sessions = append(rep.Sessions, ws)
		}
		return rep, nil
	}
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
	svc := service.New(service.Options{Mux: a.mux, FetchPeer: appPeerReportFetcher()})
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
	svc := service.New(service.Options{Mux: a.mux, FetchPeer: appPeerReportFetcher()})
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
