package service

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/convert"
	"github.com/agentswitch-org/ax/internal/meta"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/peerlink"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/shell"
	"github.com/agentswitch-org/ax/internal/view"
)

const (
	forkTransferTimeout = 45 * time.Second
	maxForkIRBytes      = 64 << 20
)

type ForkOptions struct {
	ID       string          `json:"id"`
	DestHost string          `json:"dest_host,omitempty"`
	Harness  string          `json:"harness,omitempty"`
	Dir      string          `json:"dir,omitempty"`
	Model    string          `json:"model,omitempty"`
	Name     string          `json:"name,omitempty"`
	Yolo     bool            `json:"yolo,omitempty"`
	Args     string          `json:"args,omitempty"`
	Target   string          `json:"target,omitempty"`
	Location *TargetLocation `json:"location,omitempty"`
	Launch   *bool           `json:"launch,omitempty"`
	Focus    bool            `json:"focus,omitempty"`
}

type ForkResult struct {
	ID          string          `json:"id"`
	Key         string          `json:"key"`
	Host        string          `json:"host,omitempty"`
	Harness     string          `json:"harness"`
	Dir         string          `json:"dir"`
	Model       string          `json:"model,omitempty"`
	Name        string          `json:"name,omitempty"`
	Messages    int             `json:"messages"`
	Launched    bool            `json:"launched"`
	LaunchError string          `json:"launch_error,omitempty"`
	PaneID      string          `json:"pane_id,omitempty"`
	Location    *TargetLocation `json:"location,omitempty"`
	Losses      map[string]int  `json:"losses,omitempty"`
	Notes       map[string]int  `json:"notes,omitempty"`
}

func (s *Service) Fork(ctx context.Context, opts ForkOptions) (ForkResult, error) {
	if err := ctx.Err(); err != nil {
		return ForkResult{}, err
	}
	cfg, m, err := s.configAndMux()
	if err != nil {
		return ForkResult{}, err
	}

	rawDestHost := strings.TrimSpace(opts.DestHost)
	var (
		localForkID  string
		srcHost      string
		srcOwnerKind string
		srcRelayConn *peerlink.Conn
		srcSSHTarget string
		srcSess      session.Session
		conv         convert.Conversation
	)
	if host, remoteID, isPeer, useRelay, relayConn, pErr := s.resolvePeerKey(cfg, opts.ID); isPeer {
		if pErr != nil {
			return ForkResult{}, pErr
		}
		srcHost = host
		wantOwner := "ssh"
		if useRelay {
			wantOwner = "relay"
		}
		srcOwnerKind = wantOwner
		if resolved, _, rErr := s.resolveSessionForOwner(cfg, host+"/"+remoteID, wantOwner, relayConn); rErr == nil {
			srcSess = resolved
		}
		if useRelay {
			// With an explicit destination directory and harness we don't need
			// transcript metadata to fill defaults. Keep same-owner forks on
			// that connection. Never replay a write if its reply is lost.
			rp, pErr := s.requireExpectedRelayConn(host, relayConn)
			if pErr != nil {
				return ForkResult{}, pErr
			}
			if rp.cap.LocalFork && (rawDestHost == host || rawDestHost == "") && strings.TrimSpace(opts.Dir) != "" && strings.TrimSpace(opts.Harness) != "" {
				localForkID, srcRelayConn = remoteID, relayConn
			} else {
				conv, srcRelayConn, err = s.relayExportIR(ctx, host, remoteID, relayConn)
			}
		} else {
			if h, ok := findConfiguredHost(cfg, host); ok {
				srcSSHTarget = sshTargetKey(h)
			}
			conv, err = peerExportIR(ctx, cfg, host, remoteID)
		}
		if err != nil {
			return ForkResult{}, err
		}
	} else {
		srcSess, _, err = s.resolveLocalSession(cfg, opts.ID)
		if err != nil {
			return ForkResult{}, err
		}
		srcH, _ := lookupHarness(cfg.Harnesses, srcSess.Harness)
		var destination string
		if rawDestHost == "" || strings.EqualFold(rawDestHost, "local") {
			dstH, _ := lookupHarness(cfg.Harnesses, cmp.Or(strings.TrimSpace(opts.Harness), srcSess.Harness))
			destination = dstH.Format
		}
		conv, err = convert.LoadForForkTo(cmp.Or(srcH.Format, srcSess.Format, srcSess.Harness), srcSess, destination)
		if err != nil {
			return ForkResult{}, err
		}
	}

	destHost := srcHost
	if strings.EqualFold(rawDestHost, "local") {
		destHost = ""
	} else if rawDestHost != "" {
		destHost = rawDestHost
	}

	dstHarnessName := cmp.Or(strings.TrimSpace(opts.Harness), conv.Source.Harness, srcSess.Harness, cfg.DefaultHarness)
	if dstHarnessName == "" || strings.HasPrefix(dstHarnessName, "-") || !noControlChars(dstHarnessName) {
		return ForkResult{}, fmt.Errorf("%w: invalid destination harness %q", ErrInvalidInput, dstHarnessName)
	}

	dstDir := strings.TrimSpace(opts.Dir)
	if dstDir == "" && destHost == srcHost {
		dstDir = cmp.Or(conv.Source.Dir, srcSess.Dir)
	}
	if dstDir == "" || !noControlChars(dstDir) {
		return ForkResult{}, fmt.Errorf("%w: destination directory is required", ErrInvalidInput)
	}

	dstModel := sanitizeForkModel(opts.Model)
	if !noControlChars(dstModel) {
		return ForkResult{}, fmt.Errorf("%w: invalid model", ErrInvalidInput)
	}
	dstName := strings.TrimSpace(opts.Name)
	if !noControlChars(dstName) {
		return ForkResult{}, fmt.Errorf("%w: invalid session name", ErrInvalidInput)
	}
	dstArgs := strings.TrimSpace(opts.Args)
	if !noControlChars(dstArgs) {
		return ForkResult{}, fmt.Errorf("%w: invalid launch arguments", ErrInvalidInput)
	}
	if dstArgs != "" {
		if _, err := shell.SplitPosix(dstArgs); err != nil {
			return ForkResult{}, fmt.Errorf("%w: invalid launch arguments: %v", ErrInvalidInput, err)
		}
	}

	shouldLaunch := opts.Launch == nil || *opts.Launch

	if destHost == "" {
		dstH, ok := lookupHarness(cfg.Harnesses, dstHarnessName)
		if !ok {
			return ForkResult{}, fmt.Errorf("%w: unknown destination harness %q", ErrInvalidInput, dstHarnessName)
		}
		if !convert.SupportsWrite(dstH.Format) {
			return ForkResult{}, fmt.Errorf("%w: forking into %s is not supported natively; choose claude, codex, pi, omp, or agy", ErrInvalidInput, dstH.Name)
		}
		absDir, absErr := filepath.Abs(config.ExpandHome(dstDir))
		if absErr != nil {
			return ForkResult{}, absErr
		}
		if !config.DirExists(absDir) {
			return ForkResult{}, fmt.Errorf("%w: directory does not exist: %s", ErrInvalidInput, absDir)
		}
		conv.Source.Dir = absDir
		if dstName != "" {
			conv.Source.Name = dstName
		}
		writeRes, wErr := convert.Write(conv, dstH, true)
		if wErr != nil {
			return ForkResult{}, wErr
		}
		if dstName != "" {
			_ = meta.Update(writeRes.ID, func(m *meta.Meta) {
				m.Name = dstName
			})
		}
		res := ForkResult{
			ID:       writeRes.ID,
			Key:      writeRes.ID,
			Harness:  dstH.Name,
			Dir:      absDir,
			Model:    dstModel,
			Name:     dstName,
			Messages: writeRes.Messages,
			Losses:   writeRes.Losses,
			Notes:    writeRes.Notes,
		}
		if shouldLaunch {
			if m == nil || !m.Active() || !m.HasWindows() {
				res.LaunchError = ErrNoMux.Error()
			} else {
				newSess := session.Session{
					Details: session.Details{
						ID:      writeRes.ID,
						Harness: dstH.Name,
						Dir:     absDir,
						Model:   dstModel,
						Name:    dstName,
						Title:   cmp.Or(dstName, conv.Source.Title, filepath.Base(absDir)),
					},
					Format:   dstH.Format,
					File:     writeRes.Path,
					Database: antigravitySummaryDB(dstH),
				}
				cmd, placeDir, bErr := buildResumeCommandWithModel(cfg, dstH, newSess, dstModel, opts.Yolo, dstArgs)
				if bErr != nil {
					res.LaunchError = bErr.Error()
				} else {
					var (
						placedLoc mux.Location
						paneID    string
						openErr   error
					)
					destination := cmp.Or(strings.TrimSpace(opts.Target), cfg.MuxGroup)
					if opts.Location != nil {
						destination = opts.Location.Instance
						placedLoc, paneID, openErr = s.placeAgentInLocation(cfg, m, opts.Location, placeDir, view.WindowTitle(newSess, mux.BackendName(m, cfg)), newSess.ID, cmd)
					} else {
						openErr = m.Open(placeDir, view.WindowTitle(newSess, mux.BackendName(m, cfg)), cmd, newSess.ID, destination, opts.Focus)
					}
					if openErr == nil {
						var confirmed mux.Pane
						confirmed, openErr = confirmOMPResume(ctx, m, cfg, dstH, destination, dstArgs, newSess.ID, paneID)
						if confirmed.ID != "" {
							placedLoc, paneID = confirmed.Location, confirmed.ID
						}
					}
					if openErr != nil {
						res.LaunchError = openErr.Error()
					} else {
						res.Launched = true
						res.PaneID = paneID
						if placedLoc.IsTarget() {
							tl := toTargetLocation(placedLoc)
							res.Location = &tl
						}
						s.markRecentlyOpened(newSess.ID)
					}
				}
			}
		}
		s.NotifyRefresh()
		return res, nil
	}

	// Don't send a second, native representation to a portable-only destination.
	if dst, ok := lookupHarness(cfg.Harnesses, dstHarnessName); ok && dst.Format != "pi" && dst.Format != "omp" {
		conv.PiEntries = nil
	}
	samePeerHost := srcHost != "" && destHost == srcHost
	useDestRelay := s.isRelayHost(cfg, destHost)
	var expectedRelayConn *peerlink.Conn
	if samePeerHost {
		if srcOwnerKind == "relay" {
			useDestRelay = true
			expectedRelayConn = srcRelayConn
		} else if srcOwnerKind == "ssh" {
			if useDestRelay {
				return ForkResult{}, fmt.Errorf("%w: peer ownership changed during fork on %s", ErrNotFound, destHost)
			}
		}
	}
	if useDestRelay {
		conv.Source.Dir = dstDir
		if dstName != "" && conv.Source.Title == "" {
			conv.Source.Title = dstName
		}
		req := peerlink.ImportIRReq{
			Conversation: conv,
			Harness:      dstHarnessName,
			Dir:          dstDir,
			Model:        dstModel,
			Name:         dstName,
			Yolo:         opts.Yolo,
			Args:         dstArgs,
			Target:       opts.Target,
			Location:     toPeerLinkLocation(opts.Location, destHost),
			Launch:       shouldLaunch,
			Focus:        opts.Focus,
		}
		var res ForkResult
		rConn := expectedRelayConn
		if localForkID != "" {
			res, err = s.relayForkLocal(ctx, destHost, localForkID, req, expectedRelayConn)
		} else {
			res, rConn, err = s.relayImportIR(ctx, destHost, req, expectedRelayConn)
		}
		if err != nil {
			return ForkResult{}, err
		}
		if res.Launched {
			s.recordLaunchedPeerSession(destHost, LaunchResult{
				ID:       res.ID,
				Host:     destHost,
				Harness:  res.Harness,
				Dir:      res.Dir,
				Location: res.Location,
			}, "relay", rConn, "")
		}
		s.invalidatePeer(cfg, destHost)
		s.NotifyRefresh()
		return res, nil
	}

	dstHostCfg, ok := findConfiguredHost(cfg, destHost)
	if !ok {
		return ForkResult{}, fmt.Errorf("%w: unknown destination host %q", ErrInvalidInput, destHost)
	}
	if samePeerHost && srcOwnerKind == "ssh" && srcSSHTarget != "" && sshTargetKey(dstHostCfg) != srcSSHTarget {
		return ForkResult{}, fmt.Errorf("%w: peer endpoint changed during fork on %s", ErrNotFound, destHost)
	}
	resolvedDir, dirErr := verifyRemoteDir(ctx, dstHostCfg, dstDir)
	if dirErr != nil {
		return ForkResult{}, dirErr
	}
	dstDir = resolvedDir
	conv.Source.Dir = dstDir
	if dstName != "" && conv.Source.Title == "" {
		conv.Source.Title = dstName
	}
	writeRes, err := peerImportIR(ctx, cfg, destHost, conv, dstHarnessName, dstDir, dstName)
	if err != nil {
		return ForkResult{}, err
	}
	res := ForkResult{
		ID:       writeRes.ID,
		Key:      destHost + "/" + writeRes.ID,
		Host:     destHost,
		Harness:  cmp.Or(writeRes.Harness, dstHarnessName),
		Dir:      dstDir,
		Model:    dstModel,
		Name:     dstName,
		Messages: writeRes.Messages,
		Losses:   writeRes.Losses,
		Notes:    writeRes.Notes,
	}
	if shouldLaunch {
		rErr := peerResume(ctx, cfg, destHost, writeRes.ID, ResumeOptions{
			Model:    dstModel,
			Yolo:     opts.Yolo,
			Args:     dstArgs,
			Target:   opts.Target,
			Location: opts.Location,
			NoFocus:  !opts.Focus,
		})
		if rErr != nil {
			res.LaunchError = rErr.Error()
		} else {
			res.Launched = true
			s.recordLaunchedPeerSession(destHost, LaunchResult{
				ID:      writeRes.ID,
				Host:    destHost,
				Harness: res.Harness,
				Dir:     dstDir,
			}, "ssh", nil, sshTargetKey(dstHostCfg))
		}
	}
	s.invalidatePeer(cfg, destHost)
	s.NotifyRefresh()
	return res, nil
}

func sanitizeForkModel(model string) string {
	m := strings.TrimSpace(model)
	switch strings.ToLower(m) {
	case "", "unknown", "ax-import", "?":
		return ""
	default:
		return m
	}
}

func antigravitySummaryDB(h config.Harness) string {
	if h.Format != "antigravity" {
		return ""
	}
	for _, store := range h.EffectiveStores() {
		if store.Xlate == "" && filepath.Base(store.DB) == "conversation_summaries.db" {
			return store.DB
		}
	}
	return ""
}

func peerExportIR(ctx context.Context, cfg config.Config, host, id string) (convert.Conversation, error) {
	h, ok := findConfiguredHost(cfg, host)
	if !ok || !validPeerSessionID(id) {
		return convert.Conversation{}, fmt.Errorf("%w: invalid peer Session key", ErrInvalidInput)
	}
	cmd, err := remoteAXCommand(h, false, "convert", "--export-ir", "--", id)
	if err != nil {
		return convert.Conversation{}, fmt.Errorf("%w: %v", ErrInvalidInput, err)
	}
	pctx, cancel := context.WithTimeout(ctx, forkTransferTimeout)
	defer cancel()
	out, err := execRemoteHostLimited(pctx, cmd, maxForkIRBytes)
	if err != nil {
		return convert.Conversation{}, peerExecErr("export peer Session", host, err)
	}
	var conv convert.Conversation
	if err := json.Unmarshal(out, &conv); err != nil {
		return convert.Conversation{}, fmt.Errorf("parse exported Session from %s: %w", host, err)
	}
	return conv, nil
}

func peerImportIR(ctx context.Context, cfg config.Config, host string, conv convert.Conversation, harnessName, dir, name string) (convert.Result, error) {
	h, ok := findConfiguredHost(cfg, host)
	if !ok {
		return convert.Result{}, fmt.Errorf("%w: unknown host %q", ErrInvalidInput, host)
	}
	payload, err := json.Marshal(sanitizePortableConversation(conv))
	if err != nil {
		return convert.Result{}, err
	}
	if len(payload) > maxForkIRBytes {
		return convert.Result{}, fmt.Errorf("%w: session transcript exceeds 64 MiB transfer limit", ErrInvalidInput)
	}
	args := []string{"convert", "--import-ir", "--to=" + harnessName, "--dir=" + dir, "--allow-loss", "--json"}
	if name != "" {
		args = append(args, "--name="+name)
	}
	cmd, err := remoteAXCommand(h, false, args...)
	if err != nil {
		return convert.Result{}, fmt.Errorf("%w: %v", ErrInvalidInput, err)
	}
	pctx, cancel := context.WithTimeout(ctx, forkTransferTimeout)
	defer cancel()
	out, err := execRemoteHostWithStdinLimited(pctx, cmd, payload, 1<<20)
	if err != nil {
		return convert.Result{}, peerExecErr("import forked Session", host, err)
	}
	var report struct {
		convert.Result
		Error string `json:"error,omitempty"`
	}
	if err := json.Unmarshal(out, &report); err != nil {
		return convert.Result{}, fmt.Errorf("parse fork import response from %s: %w", host, err)
	}
	if report.Error != "" {
		return convert.Result{}, fmt.Errorf("fork import on %s: %s", host, report.Error)
	}
	if !validPeerSessionID(report.ID) {
		return convert.Result{}, fmt.Errorf("fork import on %s returned invalid Session ID", host)
	}
	return report.Result, nil
}
