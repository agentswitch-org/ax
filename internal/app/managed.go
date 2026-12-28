package app

import (
	"context"
	"fmt"
	"os"
	"time"

	"github.com/agentswitch-org/ax/internal/broker"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/finder"
	"github.com/agentswitch-org/ax/internal/harness"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/service"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/state"
	"github.com/agentswitch-org/ax/internal/ternchat"
	"github.com/agentswitch-org/ax/internal/view"
	"github.com/agentswitch-org/ax/internal/wire"
)

var errManagedChanged = service.ErrManagedChanged

// Never turn a failed revalidation into a legacy pane action or a new launch.
// A picker row can outlive both its conversation (/new) and its supervisor.
func localManaged(s session.Session) (broker.Info, bool, error) {
	return service.LocalManaged(s)
}

// ManagedViewer uses the normal picker catalog, filters and Location tree.
// Enter must not focus another terminal or launch a new copy of a stale row.
type ManagedViewer struct{}

func (ManagedViewer) PickViewer() (broker.Info, error) {
	cfg, err := config.Load()
	if err != nil {
		return broker.Info{}, err
	}
	m := mux.NewForConfig(cfg)
	a := App{mux: m, find: finder.New(m, cfg.PopupVimOn())}
	defer finder.ShutdownInputForExec()
	restore := logShellWarnings()
	defer restore()
	var selected broker.Info
	err = a.find.Pick(finder.View{Load: a.loadPickView}, func(c finder.Choice) error {
		if len(c.Picked) != 1 || c.New || c.NewArgs || c.Fork || c.Permissions != "" ||
			c.Picked[0].Host != "" || !c.Picked[0].Managed || c.Picked[0].ObservedOnly {
			return finder.SelectionError("Select one live managed Session on this host")
		}
		batch := service.OpenBatch{Focus: true, Observed: c.OMPViews, Sessions: c.Sessions}
		visit, err := batch.Visit(context.Background(), c.Picked[0])
		if err != nil || visit.Action != service.AttachViewer {
			return finder.SelectionError("Session changed; refresh and select it again")
		}
		selected = broker.Info{ID: visit.Row.ID, RunID: visit.Row.ManagedRunID}
		return nil
	})
	return selected, err
}

func (ManagedViewer) ViewerOpened(id string) {
	recordOpened(session.Session{Details: session.Details{ID: id}})
}

func attachManaged(id, runID string) error {
	// Only the viewer may consume terminal input from this point on.
	finder.ShutdownInputForExec()
	return ternchat.Attach(context.Background(), id, runID, ManagedViewer{})
}

func (a App) visitManaged(cfg config.Config, visit service.Visit) error {
	row, host := visit.Row, visit.Host
	verifyPeer := func() (map[string]bool, error) {
		if err := service.CheckVisitEndpoint(host, row, nil); err != nil {
			return nil, err
		}
		rep, err := a.verifyManagedPeer(host, row, "--popup-viewers")
		if err != nil {
			return nil, err
		}
		return popupSources(row, rep)
	}
	handled, err := mux.VisitManagedPopup(a.mux, row.ID, row.ManagedRunID, host, verifyPeer)
	if !handled {
		title := view.WindowTitle(row, mux.EffectiveMuxName(cfg))
		handled, err = mux.VisitManagedDirect(a.mux, row.ID, row.ManagedRunID, title, host, verifyPeer)
	}
	if handled {
		if err == nil {
			recordOpened(row)
		}
		return err
	}
	if row.Host != "" {
		if _, err := a.verifyManagedPeer(host, row); err != nil {
			return err
		}
		return attachPeer(host, row, nil, true)
	}
	return attachManaged(row.ID, row.ManagedRunID)
}

func startManagedResume(ctx context.Context, batch *service.OpenBatch, h config.Harness, row session.Session, override *string) (broker.Info, error) {
	var info broker.Info
	err := service.WithResumeLock(row.ID, func() error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if target, err := batch.Target(row, ""); err != nil {
			return err
		} else if target != "" {
			return errManagedChanged
		}
		if err := batch.CheckResumeObservation(ctx, row); err != nil {
			return err
		}
		if err := localAttachPreflight(h, row, resumeCmd(h, row, override)); err != nil {
			return err
		}
		if row.File != "" {
			switch h.Format {
			case "omp":
				if current, _ := session.OMPHeader(row.File); current != row.ID {
					return fmt.Errorf("omp transcript no longer identifies Session %q", row.ID)
				}
			case "pi":
				if current, omp := session.OMPHeader(row.File); omp || current != row.ID {
					return fmt.Errorf("Pi transcript no longer identifies Session %q", row.ID)
				}
			}
		}
		plan, err := resumePlan(h, row, override)
		if err != nil {
			return err
		}
		plan, err = harness.ManagedPlan(h, row.ID, plan)
		if err != nil {
			return err
		}
		if !plan.Managed() {
			return mux.ErrResumeNotManaged
		}
		if plan.Dir == "" {
			dir, err := os.Getwd()
			if err != nil {
				return err
			}
			plan.Dir = dir
		}
		if err := plan.CheckManagedExecutable(); err != nil {
			return err
		}
		if batch.Config.Shell != "" {
			if _, err := configuredNativeArgv(nil, batch.Config.Shell); err != nil {
				return err
			}
		}
		started, err := harness.StartDetached(ctx, h, row.ID, plan.Dir, plan)
		if err != nil {
			return err
		}
		if started.ID != row.ID || started.RunID == "" {
			return fmt.Errorf("resumed harness reported Session %q instead of %q; inspect before retrying", started.ID, row.ID)
		}
		info = started
		return nil
	})
	return info, err
}

func (a App) verifyManagedPeer(host config.Host, s session.Session, extra ...string) (wire.Report, error) {
	node := a.fed.nodeID(host)
	if host.Name == "" || host.Name != s.Host || node == "" {
		return wire.Report{}, errManagedChanged
	}
	rep, status, _ := fetchReport(host, append([]string{"list", "--json", "--all"}, extra...)...)
	if status != view.HostOnline {
		return wire.Report{}, fmt.Errorf("cannot verify managed Session on %q; refresh before retrying", host.Name)
	}
	err := service.VerifyManagedPeer(host, s, node, rep)
	if err == nil {
		recordHostReport(host, rep, time.Now())
	}
	return rep, err
}

// Only a verified one-hop report can distinguish a viewer of another run
// from an unproved connection. Never infer absence from an older peer.
func popupSources(row session.Session, rep wire.Report) (map[string]bool, error) {
	sources := make(map[string]bool)
	supported := false
	for _, s := range rep.Sessions {
		if s.PopupSources == nil {
			continue
		}
		if !s.Managed || s.ObservedOnly || s.State != state.Live || s.ManagedRunID == "" {
			return nil, errManagedChanged
		}
		selected := s.ID == row.ID && s.ManagedRunID == row.ManagedRunID
		supported = supported || selected
		for _, source := range *s.PopupSources {
			if _, duplicate := sources[source]; duplicate || !broker.ValidPopupSource(source) {
				return nil, errManagedChanged
			}
			sources[source] = selected
		}
	}
	if !supported {
		return nil, fmt.Errorf("cannot verify SSH popup viewers on %q; update the peer and Session supervisor", row.Host)
	}
	return sources, nil
}

// A peer can switch conversation while the picker is open. A pinned viewer
// fails closed on the owning host instead of ever resuming the old ID.
func peerVisitArgs(s session.Session, override *string) ([]string, error) {
	if s.ObservedOnly {
		return nil, service.ErrObservedOnly
	}
	if !s.Managed {
		return attachArgs(s.ID, override), nil
	}
	if s.Host == "" || s.ManagedRunID == "" {
		return nil, errManagedChanged
	}
	return []string{"__ax_view", s.ID, s.ManagedRunID}, nil
}
