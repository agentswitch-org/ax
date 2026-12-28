package app

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"time"

	"github.com/agentswitch-org/ax/internal/axdir"
	"github.com/agentswitch-org/ax/internal/broker"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/harness"
	"github.com/agentswitch-org/ax/internal/live"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/shell"
	"github.com/google/uuid"
)

func ompRestartArgs(h config.Harness, s session.Session, argv []string) ([]string, bool) {
	// A current route after /new does not make the old launch options safe
	// to replay. Require the original selector and AX's injected extension.
	path, err := filepath.Abs(axdir.StatePath("omp-tui", "route.ts"))
	if err != nil || len(argv) < 5 || argv[3] != "--extension" || argv[4] != path ||
		!(argv[1] == "--session-id" && argv[2] == s.ID || argv[1] == "--resume" && argv[2] == s.File) {
		return nil, false
	}
	args := argv[5:]
	for len(args) != 0 {
		name, _, n := live.OMPOption(args)
		if n == 0 || name == "--session-id" || name == "--resume" || name == "-r" {
			return nil, false // No positional message replay, second selector or unknown option.
		}
		args = args[n:]
	}
	skip, _ := shell.SplitPosix(h.SkipPermissions)
	guarded, _ := shell.SplitPosix(h.GuardedPermissions)
	return harness.FilterPermissionArgs("omp", argv[5:], skip, guarded)
}

func ompPermissionPlan(h config.Harness, s session.Session, mode string, extra []string) (nativeCommand, error) {
	if s.AmbiguousHistory || s.ObservedOnly || len(h.ResumeArgv) < 3 || h.ResumeArgv[1] != "--resume" || h.ResumeArgv[2] != "{transcript}" {
		return nativeCommand{}, errors.New("OMP permissions require one saved transcript and direct --resume {transcript}")
	}
	args := h.Args
	if s.Managed {
		args = "" // The running argv, not today's defaults, supplies the options.
	}
	plan, err := resumePlan(h, s, &args)
	if err != nil {
		return nativeCommand{}, err
	}
	base := plan.Argv[3:]
	if len(base) != 0 && s.Managed {
		// A custom template can already contain the options from this run.
		fixed, ok := harness.FilterPermissionArgs("omp", base, nil, nil)
		if !ok || !slices.Equal(fixed, extra[:min(len(extra), len(fixed))]) {
			return nativeCommand{}, errors.New("OMP resume options changed; nothing stopped")
		}
		extra = extra[len(fixed):]
	}
	options, err := harness.OMPPermissions(h, append(base, extra...), mode)
	if err != nil {
		return nativeCommand{}, err
	}
	if _, ok := harness.FilterPermissionArgs("omp", options, nil, nil); !ok || !harness.OMPInteractive(options) {
		return nativeCommand{}, errors.New("OMP permission resume requires interactive options without a prompt")
	}
	plan.Argv = append(plan.Argv[:3], options...)
	return plan, nil
}

func prepareOMPRestart(ctx context.Context, s session.Session, info broker.Info, plan nativeCommand) (uint64, error) {
	if info.LaunchID != s.ID || live.OMPOwners()[s.ID].PID != info.PID {
		return 0, errManagedChanged
	}
	st, err := broker.Readiness(ctx, s.ID, info.RunID)
	if err != nil {
		return 0, err
	}
	if st.Info.PID != info.PID || !st.PTYReady() || st.UnsubmittedDraft || st.FeedPhase != "" && st.FeedPhase != "idle" {
		return 0, errors.New("OMP is not ready, is busy or has unsaved input; nothing stopped")
	}
	env := shell.MergeEnv(os.Environ(), plan.Env, plan.UnsetEnv...)
	if err := live.CheckHeldOMPLease(s.ID, plan.Argv[0], plan.Dir, env); err != nil {
		return 0, err
	}
	// PTY accounting cannot see queued messages or editor text inserted by
	// extensions. Ask the original OMP context on its next route heartbeat.
	if err := verifyOMPEditorIdle(ctx, s, info); err != nil {
		return 0, err
	}
	return st.InputSeq, nil
}

func verifyOMPEditorIdle(ctx context.Context, s session.Session, info broker.Info) error {
	path := axdir.StatePath("omp-tui", strconv.Itoa(info.PID))
	nonce := uuid.NewString()
	if err := axdir.WriteFileAtomic(path+".check", []byte(nonce), 0600); err != nil {
		return err
	}
	defer os.Remove(path + ".checked")
	defer os.Remove(path + ".check")
	wait, cancel := context.WithTimeout(ctx, 3500*time.Millisecond)
	defer cancel()
	tick := time.NewTicker(40 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case <-wait.Done():
			return errors.New("cannot verify OMP editor state; save and quit OMP before restarting")
		case <-tick.C:
			data, err := os.ReadFile(path + ".checked")
			var reply struct {
				Nonce, ID, File string
				Idle            bool
			}
			if err != nil || json.Unmarshal(data, &reply) != nil || reply.Nonce != nonce {
				continue
			}
			if reply.ID != s.ID || reply.File != s.File {
				return errManagedChanged
			}
			if !reply.Idle {
				return errors.New("OMP is busy or has unsaved input; nothing stopped")
			}
			if id, _ := session.OMPHeader(s.File); id != s.ID {
				return errManagedChanged
			}
			return nil
		}
	}
}
