package app

import (
	"context"
	"errors"
	"fmt"

	"github.com/agentswitch-org/ax/internal/axlog"
	"github.com/agentswitch-org/ax/internal/broker"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/finder"
	"github.com/agentswitch-org/ax/internal/harness"
	"github.com/agentswitch-org/ax/internal/live"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/service"
	"github.com/agentswitch-org/ax/internal/session"
)

// Foreground and background use the same selection and owner checks. Only a
// foreground action may ask to relink a directory or take over the terminal.
func (a App) openSelection(choice finder.Choice, background bool) (int, error) {
	batch := service.OpenBatch{
		Config: choice.Config, Mux: a.mux, Sessions: choice.Sessions, Observed: choice.OMPViews,
		Focus: !background && len(choice.Picked) == 1,
	}
	var override *string
	if !choice.WithArgs {
		override = new(string)
	}
	var errs []error
	opened := 0
	for _, selected := range choice.Picked {
		visit, err := batch.Visit(context.Background(), selected)
		row := visit.Row
		key := session.Key(row)
		action := "visit"
		if err == nil {
			switch visit.Action {
			case service.SkipVisit:
				continue
			case service.Focused:
				if batch.Focus && !row.NonAgent {
					recordOpened(row)
				}
				continue
			case service.AttachViewer:
				err = a.visitManaged(choice.Config, visit)
			case service.OpenWindow, service.AttachHere:
				action, err = a.completeVisit(&batch, visit, choice.ResumeLocations[key], override, background)
			}
		}
		if err == nil {
			opened++
			continue
		}
		if !background && errors.Is(err, context.Canceled) {
			if len(errs) == 0 {
				return opened, err
			}
			break
		}
		// A popup takes stderr with it on exit. Keep the selection available
		// for an explicit retry, never replay a launch automatically.
		if batch.Focus && (row.Managed || mux.RexPicker() || mux.TmuxPicker() || mux.TernPicker()) {
			return opened, finder.SelectionError(err.Error())
		}
		if background {
			axlog.Printf("open window %s: %v", key, err)
		} else {
			reportAttachError(key, action, err)
		}
		errs = append(errs, fmt.Errorf("%s: %w", key, err))
	}
	if !background && len(errs) != 0 {
		exitFn(1)
		return opened, nil
	}
	return opened, errors.Join(errs...)
}

func (a App) completeVisit(batch *service.OpenBatch, visit service.Visit, dst mux.Location, override *string, background bool) (string, error) {
	cfg, focus := batch.Config, batch.Focus
	row := visit.Row
	if row.Host == "" && row.Dir != "" && !config.DirExists(row.Dir) {
		if background {
			return "open window", fmt.Errorf("directory does not exist: %s", row.Dir)
		}
		dir, err := a.resolveDir(cfg, row)
		if err != nil {
			return "relink directory", err
		}
		row.Dir = dir
	}
	h, _ := harness.LookupConfig(cfg.Harnesses, row.Harness)
	if visit.Action == service.OpenWindow {
		if focus && dst.WindowID == "" {
			if row.Host == "" && broker.Available() {
				client, herr := service.HerdrViewer(cfg, row)
				if herr != nil {
					return "open window", herr
				}
				if len(client) == 0 {
					start := func() (broker.Info, error) {
						return startManagedResume(context.Background(), batch, h, row, override)
					}
					if handled, _, err := mux.VisitManagedPopupResume(a.mux, start); handled {
						if err == nil {
							recordOpened(row)
						}
						return "resume", err
					}
					if mux.IsDirectSplit(a.mux) {
						return attachHere(batch, h, row, override, false, live.Entry{})
					}
				}
			} else if row.Host != "" && mux.IsDirectSplit(a.mux) {
				dir, cmd, endpoint, err := sessionWindowCommand(h, visit.Host, row, override)
				if err != nil {
					return "transport", err
				}
				if reused, err := mux.ReuseSSHViewer(a.mux, session.Key(row), dir, cmd, endpoint); reused || err != nil {
					if err == nil {
						recordOpened(row)
					}
					return "transport", err
				}
				mux.RecordDirectSSHViewer(a.mux, session.Key(row), dir, cmd, endpoint)
				return "transport", attachPeer(visit.Host, row, override, true)
			}
		}
		return "open window", a.openSessionWindow(cfg, h, visit.Host, row, session.Key(row), override, focus, dst)
	}
	if row.Host != "" {
		return "transport", attachPeer(visit.Host, row, override, focus)
	}
	if focus {
		return attachHere(batch, h, row, override, false, live.Entry{})
	}
	cmd := resumeCmd(h, row, override)
	if err := localAttachPreflight(h, row, cmd); err != nil {
		return "attach", err
	}
	if broker.Available() {
		cmd = nativeShellCommand(attachArgs(row.ID, override, self()))
	}
	fmt.Println(cmd)
	return "", nil
}

func attachPeer(host config.Host, row session.Session, override *string, focus bool) error {
	args, err := peerVisitArgs(row, override)
	if err != nil {
		return err
	}
	cmd, err := remoteInteractiveCommand(host, args...)
	if err != nil {
		return err
	}
	if !focus {
		fmt.Println(cmd)
		return nil
	}
	finder.ShutdownInputForExec()
	recordOpened(row)
	execRemoteAttachFn(cmd)
	return nil
}
