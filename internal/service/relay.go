package service

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"runtime"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/agentswitch-org/ax/internal/axdir"
	"github.com/agentswitch-org/ax/internal/build"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/convert"
	hostreg "github.com/agentswitch-org/ax/internal/hosts"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/peerlink"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/shell"
	"github.com/agentswitch-org/ax/internal/state"
	"github.com/agentswitch-org/ax/internal/wire"
)

const relayTransportMarker = "\x00relay"

type relayPeer struct {
	name   string
	nodeID string
	conn   *peerlink.Conn
	cap    wire.Capability
}

type relayHub struct {
	mu    sync.RWMutex
	peers map[string]*relayPeer
}

func newRelayHub() *relayHub {
	return &relayHub{peers: map[string]*relayPeer{}}
}

func (h *relayHub) get(name string) *relayPeer {
	if h == nil || name == "" {
		return nil
	}
	h.mu.RLock()
	defer h.mu.RUnlock()
	return h.peers[name]
}

func (h *relayHub) names() []string {
	if h == nil {
		return nil
	}
	h.mu.RLock()
	defer h.mu.RUnlock()
	out := make([]string, 0, len(h.peers))
	for name := range h.peers {
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}

func (s *Service) LocalNodeID() string {
	cfg, _, err := s.configAndMux()
	if err != nil {
		return axdir.LoadOrCreateNodeID("")
	}
	return axdir.LoadOrCreateNodeID(cfg.NodeID)
}

func (s *Service) RegisterRelayPeer(name, nodeID string, conn *peerlink.Conn, cap wire.Capability) (func(), error) {
	name = strings.TrimSpace(name)
	nodeID = strings.TrimSpace(nodeID)
	if !peerlink.ValidPeerName(name) || conn == nil {
		return nil, fmt.Errorf("%w: invalid relay peer registration", ErrInvalidInput)
	}
	cfg, _, err := s.configAndMux()
	if err == nil {
		localNodeID := axdir.LoadOrCreateNodeID(cfg.NodeID)
		if nodeID != "" && localNodeID != "" && nodeID == localNodeID {
			return nil, fmt.Errorf("%w: peer cannot connect to itself", ErrInvalidInput)
		}
	}
	if s.relay == nil {
		s.relay = newRelayHub()
	}

	rp := &relayPeer{
		name:   name,
		nodeID: nodeID,
		conn:   conn,
		cap:    cap,
	}

	s.relay.mu.Lock()
	if s.relay.peers == nil {
		s.relay.peers = map[string]*relayPeer{}
	}
	prev := s.relay.peers[name]
	s.relay.peers[name] = rp
	s.relay.mu.Unlock()

	if prev != nil && prev.conn != conn {
		_ = prev.conn.Close()
	}

	now := time.Now()
	s.peers.mu.Lock()
	if s.peers.entries == nil {
		s.peers.entries = map[string]*peerSnapshot{}
	}
	e, ok := s.peers.entries[name]
	if !ok {
		e = &peerSnapshot{}
		s.peers.entries[name] = e
	}
	e.nodeID = nodeID
	e.status = "online"
	e.failCount = 0
	e.lastFetched = now
	s.peers.mu.Unlock()

	s.NotifyRefresh()

	unregister := func() {
		removed := false
		s.relay.mu.Lock()
		if s.relay.peers[name] == rp {
			delete(s.relay.peers, name)
			removed = true
		}
		s.relay.mu.Unlock()
		if !removed {
			return
		}
		s.peers.mu.Lock()
		if e := s.peers.entries[name]; e != nil {
			e.status = "offline"
			e.sessions = nil
			e.runtimes = nil
			e.locations = nil
		}
		s.peers.mu.Unlock()
		s.NotifyRefresh()
	}
	return unregister, nil
}

func (s *Service) ApplyRelayReport(name string, rep wire.Report) {
	if s.peers == nil || name == "" {
		return
	}
	if s.relay.get(name) == nil {
		return
	}
	now := time.Now()
	s.peers.mu.Lock()
	if s.peers.entries == nil {
		s.peers.entries = map[string]*peerSnapshot{}
	}
	e, ok := s.peers.entries[name]
	if !ok {
		e = &peerSnapshot{}
		s.peers.entries[name] = e
	}
	applyPeerReportLocked(e, name, rep, nil, now)
	s.peers.mu.Unlock()
	s.NotifyRefresh()
}

func (s *Service) isConfiguredRelayPeer(cfg config.Config, name string) bool {
	for _, p := range cfg.Server.Peers {
		if strings.TrimSpace(p.Name) == name {
			return true
		}
	}
	return false
}

func (s *Service) isRelayHost(cfg config.Config, name string) bool {
	if s.relay.get(name) != nil {
		return true
	}
	if s.isConfiguredRelayPeer(cfg, name) {
		if _, isSSH := findConfiguredHost(cfg, name); !isSSH {
			return true
		}
	}
	return false
}

func (s *Service) hasPeerHost(cfg config.Config, name string) bool {
	if _, ok := findConfiguredHost(cfg, name); ok {
		return true
	}
	return s.isRelayHost(cfg, name)
}

func (s *Service) allPeerHosts(cfg config.Config) []config.Host {
	hosts := hostreg.Merge(cfg.Hosts)
	seen := make(map[string]bool, len(hosts))
	for _, h := range hosts {
		seen[h.Name] = true
	}
	for _, p := range cfg.Server.Peers {
		name := strings.TrimSpace(p.Name)
		if name != "" && !seen[name] {
			seen[name] = true
			hosts = append(hosts, config.Host{Name: name, Transport: relayTransportMarker})
		}
	}
	for _, name := range s.relay.names() {
		if name != "" && !seen[name] {
			seen[name] = true
			hosts = append(hosts, config.Host{Name: name, Transport: relayTransportMarker})
		}
	}
	return hosts
}

func (s *Service) configuredHostNamesWithRelay(cfg config.Config) []string {
	hosts := s.allPeerHosts(cfg)
	out := make([]string, 0, len(hosts)+1)
	out = append(out, "local")
	for _, h := range hosts {
		name := strings.TrimSpace(h.Name)
		if name != "" && !strings.EqualFold(name, "local") && !slices.Contains(out, name) {
			out = append(out, name)
		}
	}
	return out
}

func (s *Service) visibleHostNamesWithRelay(cfg config.Config, peerStatus map[string]string) []string {
	all := s.configuredHostNamesWithRelay(cfg)
	out := make([]string, 0, len(all))
	for _, name := range all {
		if name != "local" {
			st := peerStatus[name]
			if st == "self" || st == "duplicate" {
				continue
			}
		}
		out = append(out, name)
	}
	return out
}

func (s *Service) requireRelayConn(host string) (*relayPeer, error) {
	rp := s.relay.get(host)
	if rp == nil {
		return nil, fmt.Errorf("host %s is offline", host)
	}
	return rp, nil
}

func mapRelayErr(action, host string, err error) error {
	if err == nil {
		return nil
	}
	var re *peerlink.RPCError
	if errors.As(err, &re) {
		switch re.Code {
		case peerlink.ErrCodeNotFound:
			return fmt.Errorf("%w: %s", ErrNotFound, re.Message)
		case peerlink.ErrCodeInvalidInput:
			return fmt.Errorf("%w: %s", ErrInvalidInput, re.Message)
		case peerlink.ErrCodeAmbiguous:
			return fmt.Errorf("%w: %s", ErrAmbiguousID, re.Message)
		case peerlink.ErrCodeNoMux:
			return fmt.Errorf("%w: %s", ErrNoMux, re.Message)
		default:
			return fmt.Errorf("%s on %s: %s", action, host, re.Message)
		}
	}
	if errors.Is(err, peerlink.ErrClosed) {
		return fmt.Errorf("%s on %s: host disconnected", action, host)
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return fmt.Errorf("%s on %s: connection timed out", action, host)
	}
	return fmt.Errorf("%s on %s: %w", action, host, err)
}

func ClassifyServiceErr(err error) (string, string) {
	if err == nil {
		return "", ""
	}
	switch {
	case errors.Is(err, ErrNotFound):
		return peerlink.ErrCodeNotFound, err.Error()
	case errors.Is(err, ErrInvalidInput):
		return peerlink.ErrCodeInvalidInput, err.Error()
	case errors.Is(err, ErrAmbiguousID):
		return peerlink.ErrCodeAmbiguous, err.Error()
	case errors.Is(err, ErrNoMux):
		return peerlink.ErrCodeNoMux, err.Error()
	default:
		return peerlink.ErrCodeInternal, err.Error()
	}
}

func toPeerLinkLocation(loc *TargetLocation, stripHost string) *peerlink.TargetLocation {
	if loc == nil {
		return nil
	}
	inst := strings.TrimSpace(loc.Instance)
	if stripHost != "" && strings.HasPrefix(inst, stripHost+"::") {
		inst = strings.TrimPrefix(inst, stripHost+"::")
	}
	return &peerlink.TargetLocation{
		Instance:    inst,
		SessionID:   strings.TrimSpace(loc.SessionID),
		Session:     strings.TrimSpace(loc.Session),
		WindowID:    strings.TrimSpace(loc.WindowID),
		Window:      strings.TrimSpace(loc.Window),
		DisplayPath: strings.TrimSpace(loc.DisplayPath),
	}
}

func fromPeerLinkLocation(loc *peerlink.TargetLocation, host string) *TargetLocation {
	if loc == nil {
		return nil
	}
	inst := strings.TrimSpace(loc.Instance)
	if host != "" && !strings.HasPrefix(inst, host+"::") {
		inst = host + "::" + cmp.Or(inst, "tmux")
	}
	return &TargetLocation{
		Instance:    inst,
		SessionID:   loc.SessionID,
		Session:     loc.Session,
		WindowID:    loc.WindowID,
		Window:      loc.Window,
		DisplayPath: loc.DisplayPath,
	}
}

func (s *Service) relayRefreshNow(ctx context.Context, host string) bool {
	rp := s.relay.get(host)
	if rp == nil {
		return false
	}
	rctx, cancel := context.WithTimeout(ctx, peerFetchTimeout)
	defer cancel()
	var rep wire.Report
	if err := rp.conn.Call(rctx, peerlink.MethodReport, nil, &rep); err != nil {
		return false
	}
	s.ApplyRelayReport(host, rep)
	return true
}

func (s *Service) relayTurns(ctx context.Context, host, id string, limit int, includeTools bool) ([]session.Turn, session.LiveStatus, string, error) {
	rp, err := s.requireRelayConn(host)
	if err != nil {
		return nil, session.LiveStatus{}, "", err
	}
	rctx, cancel := context.WithTimeout(ctx, peerActionTimeout)
	defer cancel()
	var res peerlink.TurnsRes
	err = rp.conn.Call(rctx, peerlink.MethodTurns, peerlink.TurnsReq{
		SessionID:    id,
		Limit:        limit,
		IncludeTools: includeTools,
	}, &res)
	if err != nil {
		return nil, session.LiveStatus{}, "", mapRelayErr("read peer Session", host, err)
	}
	resolved := ""
	if validPeerSessionID(res.ResolvedID) && res.ResolvedID != id {
		resolved = res.ResolvedID
	}
	return res.Turns, res.LiveStatus, resolved, nil
}

func (s *Service) relaySend(ctx context.Context, host, id string, opts SendOptions) error {
	rp, err := s.requireRelayConn(host)
	if err != nil {
		return err
	}
	rctx, cancel := context.WithTimeout(ctx, peerActionTimeout)
	defer cancel()
	err = rp.conn.Call(rctx, peerlink.MethodSend, peerlink.SendReq{
		SessionID: id,
		Text:      opts.Text,
		Enter:     opts.Enter,
		Interrupt: opts.Interrupt,
	}, nil)
	return mapRelayErr("send to peer Session", host, err)
}

func (s *Service) relayLaunch(ctx context.Context, cfg config.Config, host string, opts LaunchOptions) (LaunchResult, error) {
	rp, err := s.requireRelayConn(host)
	if err != nil {
		return LaunchResult{}, err
	}
	hName := cmp.Or(strings.TrimSpace(opts.Harness), cfg.DefaultHarness)
	if strings.EqualFold(hName, "shell") {
		return LaunchResult{}, fmt.Errorf("%w: plain shell launch is only supported on local multiplexer Targets; choose an agent harness for remote hosts", ErrInvalidInput)
	}
	if opts.Location != nil {
		if inst := strings.TrimSpace(opts.Location.Instance); inst != "" {
			prefix, _, tagged := strings.Cut(inst, "::")
			if !tagged || prefix != host {
				return LaunchResult{}, fmt.Errorf("%w: target location does not belong to host %q", ErrInvalidInput, host)
			}
		}
	}
	rctx, cancel := context.WithTimeout(ctx, peerLaunchTimeout)
	defer cancel()
	var res peerlink.LaunchRes
	err = rp.conn.Call(rctx, peerlink.MethodLaunch, peerlink.LaunchReq{
		Harness:  hName,
		Dir:      strings.TrimSpace(opts.Dir),
		Model:    strings.TrimSpace(opts.Model),
		Yolo:     opts.Yolo,
		Args:     opts.Args,
		Target:   strings.TrimSpace(opts.Target),
		Location: toPeerLinkLocation(opts.Location, host),
		Focus:    opts.Focus,
	}, &res)
	if err != nil {
		return LaunchResult{}, mapRelayErr("launch peer Session", host, err)
	}
	if !validPeerSessionID(res.ID) {
		return LaunchResult{}, fmt.Errorf("launch peer Session on %s: invalid returned Session id %q", host, res.ID)
	}
	return LaunchResult{
		ID:       res.ID,
		Host:     host,
		Harness:  cmp.Or(res.Harness, hName),
		Dir:      cmp.Or(res.Dir, strings.TrimSpace(opts.Dir)),
		PaneID:   "remote:" + host + "/" + res.ID,
		Location: fromPeerLinkLocation(res.Location, host),
	}, nil
}

func (s *Service) relayResume(ctx context.Context, host, id string, opts ResumeOptions) error {
	rp, err := s.requireRelayConn(host)
	if err != nil {
		return err
	}
	rctx, cancel := context.WithTimeout(ctx, peerActionTimeout)
	defer cancel()
	err = rp.conn.Call(rctx, peerlink.MethodResume, peerlink.ResumeReq{
		SessionID:     id,
		Model:         strings.TrimSpace(opts.Model),
		Yolo:          opts.Yolo,
		Args:          strings.TrimSpace(opts.Args),
		Target:        strings.TrimSpace(opts.Target),
		Location:      toPeerLinkLocation(opts.Location, host),
		NoFocus:       opts.NoFocus,
		RestoreTarget: opts.RestoreTarget,
	}, nil)
	return mapRelayErr("resume peer Session", host, err)
}

func (s *Service) relayKill(ctx context.Context, host, id string) error {
	rp, err := s.requireRelayConn(host)
	if err != nil {
		return err
	}
	rctx, cancel := context.WithTimeout(ctx, peerActionTimeout)
	defer cancel()
	err = rp.conn.Call(rctx, peerlink.MethodKill, peerlink.KillReq{SessionID: id}, nil)
	return mapRelayErr("kill peer Session", host, err)
}

func (s *Service) relayUpdateMeta(ctx context.Context, host, id string, patch MetaPatch) error {
	rp, err := s.requireRelayConn(host)
	if err != nil {
		return err
	}
	rctx, cancel := context.WithTimeout(ctx, peerActionTimeout)
	defer cancel()
	err = rp.conn.Call(rctx, peerlink.MethodSetMeta, peerlink.SetMetaReq{
		SessionID:    id,
		Name:         patch.Name,
		Group:        patch.Group,
		AddLabels:    patch.AddLabels,
		RemoveLabels: patch.RemoveLabels,
		Archived:     patch.Archived,
	}, nil)
	return mapRelayErr("update peer Session metadata", host, err)
}

func (s *Service) relaySetPermissions(ctx context.Context, host, id, mode string) error {
	rp, err := s.requireRelayConn(host)
	if err != nil {
		return err
	}
	rctx, cancel := context.WithTimeout(ctx, peerActionTimeout)
	defer cancel()
	err = rp.conn.Call(rctx, peerlink.MethodSetPermissions, peerlink.SetPermissionsReq{
		SessionID: id,
		Mode:      mode,
	}, nil)
	return mapRelayErr("update peer Session permissions", host, err)
}

func (s *Service) relaySearchHost(ctx context.Context, host, query string, limit int) ([]SearchHit, error) {
	rp, err := s.requireRelayConn(host)
	if err != nil {
		return nil, err
	}
	rctx, cancel := context.WithTimeout(ctx, peerFetchTimeout)
	defer cancel()
	var res peerlink.SearchRes
	err = rp.conn.Call(rctx, peerlink.MethodSearch, peerlink.SearchReq{Query: query, Limit: limit}, &res)
	if err != nil {
		return nil, mapRelayErr("search peer Sessions", host, err)
	}
	out := make([]SearchHit, 0, len(res.Hits))
	for _, h := range res.Hits {
		if !validPeerSessionID(h.ID) {
			continue
		}
		m := h.Matches
		if m < 1 {
			m = 1
		}
		out = append(out, SearchHit{
			ID:      h.ID,
			Host:    host,
			Harness: h.Harness,
			Title:   h.Title,
			Name:    h.Name,
			Dir:     h.Dir,
			Matches: m,
			Lines:   h.Lines,
		})
	}
	return out, nil
}

func (s *Service) relayCheckHost(ctx context.Context, host string) HostCheckResult {
	rp := s.relay.get(host)
	if rp == nil {
		return HostCheckResult{Host: host, Online: false, Error: "host is offline"}
	}
	rctx, cancel := context.WithTimeout(ctx, remoteProbeTimeout)
	defer cancel()
	start := time.Now()
	var res peerlink.CheckRes
	err := rp.conn.Call(rctx, peerlink.MethodCheck, nil, &res)
	latency := time.Since(start).Milliseconds()
	if err != nil {
		return HostCheckResult{
			Host:      host,
			Online:    false,
			LatencyMS: latency,
			Error:     mapRelayErr("check host", host, err).Error(),
		}
	}
	return HostCheckResult{
		Host:                  host,
		NodeID:                cmp.Or(res.NodeID, rp.nodeID),
		Online:                true,
		LatencyMS:             latency,
		OS:                    res.OS,
		Shell:                 res.Shell,
		Home:                  res.Home,
		Harnesses:             res.Harnesses,
		RecentDirs:            res.RecentDirs,
		RecentDirsByHarness:   res.RecentDirsByHarness,
		RecentModelsByHarness: res.RecentModelsByHarness,
	}
}

func (s *Service) relayBrowseDirs(ctx context.Context, host, query string) HostDirsResult {
	rp := s.relay.get(host)
	if rp == nil {
		return HostDirsResult{Host: host, Online: false, Prefix: query, Dirs: []string{}, Error: "host is offline"}
	}
	rctx, cancel := context.WithTimeout(ctx, remoteProbeTimeout)
	defer cancel()
	var res peerlink.DirsRes
	err := rp.conn.Call(rctx, peerlink.MethodDirs, peerlink.DirsReq{Prefix: query}, &res)
	if err != nil {
		return HostDirsResult{
			Host:   host,
			Online: false,
			Prefix: query,
			Dirs:   []string{},
			Error:  mapRelayErr("browse dirs", host, err).Error(),
		}
	}
	dirs := res.Dirs
	if dirs == nil {
		dirs = []string{}
	}
	return HostDirsResult{
		Host:       host,
		Online:     true,
		Home:       res.Home,
		Prefix:     res.Prefix,
		Exists:     res.Exists,
		Dirs:       dirs,
		RecentDirs: res.RecentDirs,
	}
}

func (s *Service) relayExportIR(ctx context.Context, host, id string) (convert.Conversation, error) {
	rp, err := s.requireRelayConn(host)
	if err != nil {
		return convert.Conversation{}, err
	}
	rctx, cancel := context.WithTimeout(ctx, forkTransferTimeout)
	defer cancel()
	var res peerlink.ExportIRRes
	err = rp.conn.Call(rctx, peerlink.MethodExportIR, peerlink.ExportIRReq{SessionID: id}, &res)
	if err != nil {
		return convert.Conversation{}, mapRelayErr("export peer Session", host, err)
	}
	return res.Conversation, nil
}

func (s *Service) relayImportIR(ctx context.Context, host string, req peerlink.ImportIRReq) (ForkResult, error) {
	rp, err := s.requireRelayConn(host)
	if err != nil {
		return ForkResult{}, err
	}
	rctx, cancel := context.WithTimeout(ctx, forkTransferTimeout)
	defer cancel()
	var res peerlink.ImportIRRes
	err = rp.conn.Call(rctx, peerlink.MethodImportIR, req, &res)
	if err != nil {
		return ForkResult{}, mapRelayErr("import peer Session", host, err)
	}
	return ForkResult{
		ID:          res.ID,
		Key:         host + "/" + res.ID,
		Host:        host,
		Harness:     cmp.Or(res.Harness, req.Harness),
		Dir:         cmp.Or(res.Dir, req.Dir),
		Model:       cmp.Or(res.Model, req.Model),
		Name:        cmp.Or(res.Name, req.Name),
		Messages:    res.Messages,
		Launched:    res.Launched,
		LaunchError: res.LaunchError,
		PaneID:      res.PaneID,
		Location:    fromPeerLinkLocation(res.Location, host),
		Losses:      res.Losses,
		Notes:       res.Notes,
	}, nil
}

func (s *Service) relaySaveAttachments(ctx context.Context, host, remoteID string, batch []AttachmentUpload) ([]AttachmentResult, error) {
	rp, err := s.requireRelayConn(host)
	if err != nil {
		return nil, err
	}
	results := make([]AttachmentResult, 0, len(batch))
	for _, item := range batch {
		rctx, cancel := context.WithTimeout(ctx, peerUploadTimeout)
		var beginRes peerlink.UploadBeginRes
		err := rp.conn.Call(rctx, peerlink.MethodUploadBegin, peerlink.UploadBeginReq{
			SessionID: remoteID,
			Name:      item.Name,
			MIME:      item.MIME,
			Size:      int64(len(item.Data)),
		}, &beginRes)
		if err != nil {
			cancel()
			return nil, mapRelayErr("upload attachment", host, err)
		}
		for off := 0; off < len(item.Data); off += peerlink.TransferChunkCap {
			end := min(off+peerlink.TransferChunkCap, len(item.Data))
			if err := rp.conn.Call(rctx, peerlink.MethodUploadChunk, peerlink.UploadChunkReq{
				UploadID: beginRes.UploadID,
				Data:     item.Data[off:end],
			}, nil); err != nil {
				cancel()
				return nil, mapRelayErr("upload attachment", host, err)
			}
		}
		var att peerlink.AttachmentResult
		err = rp.conn.Call(rctx, peerlink.MethodUploadCommit, peerlink.UploadCommitReq{
			UploadID: beginRes.UploadID,
		}, &att)
		cancel()
		if err != nil {
			return nil, mapRelayErr("upload attachment", host, err)
		}
		results = append(results, AttachmentResult{
			Path: att.Path,
			Name: att.Name,
			MIME: att.MIME,
			Size: att.Size,
			Kind: att.Kind,
		})
	}
	return results, nil
}

func (s *Service) relayOpenMedia(ctx context.Context, host, remoteID, cleanReq string, opts MediaOpenOptions) (*MediaFile, error) {
	rp, err := s.requireRelayConn(host)
	if err != nil {
		return nil, err
	}
	rctx, cancel := context.WithTimeout(ctx, peerUploadTimeout)
	defer cancel()
	var openRes peerlink.MediaOpenRes
	err = rp.conn.Call(rctx, peerlink.MethodMediaOpen, peerlink.MediaOpenReq{
		SessionID:  remoteID,
		Path:       cleanReq,
		MetaOnly:   opts.MetaOnly,
		HasRange:   opts.HasRange,
		RangeStart: opts.RangeStart,
		RangeEnd:   opts.RangeEnd,
	}, &openRes)
	if err != nil {
		return nil, mapRelayErr("read peer media", host, err)
	}
	if opts.MetaOnly {
		return &MediaFile{
			Name:        openRes.Name,
			ContentType: openRes.ContentType,
			Kind:        openRes.Kind,
			ModTime:     openRes.ModTime,
			Size:        openRes.Size,
		}, nil
	}
	var buf bytes.Buffer
	if len(openRes.Data) > 0 {
		buf.Write(openRes.Data)
	}
	if !openRes.EOF && openRes.HandleID != "" {
		defer func() {
			cctx, ccancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer ccancel()
			_ = rp.conn.Call(cctx, peerlink.MethodMediaClose, peerlink.MediaCloseReq{HandleID: openRes.HandleID}, nil)
		}()
		for int64(buf.Len()) <= MaxMediaBytes {
			var chunk peerlink.MediaReadRes
			if err := rp.conn.Call(rctx, peerlink.MethodMediaRead, peerlink.MediaReadReq{
				HandleID: openRes.HandleID,
				Limit:    peerlink.TransferChunkCap,
			}, &chunk); err != nil {
				return nil, mapRelayErr("read peer media", host, err)
			}
			if len(chunk.Data) > 0 {
				buf.Write(chunk.Data)
			}
			if chunk.EOF || len(chunk.Data) == 0 {
				break
			}
		}
	}
	data := buf.Bytes()
	return &MediaFile{
		Name:        openRes.Name,
		ContentType: openRes.ContentType,
		Kind:        openRes.Kind,
		ModTime:     openRes.ModTime,
		Data:        data,
		Reader:      bytes.NewReader(data),
		Size:        openRes.Size,
	}, nil
}

func (s *Service) OpenRelayPTY(ctx context.Context, plan TerminalPlan, cols, rows uint16) (*peerlink.PTYStream, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	host, remoteID, isPeer, err := splitPeerKey(plan.SessionID)
	if err != nil || !isPeer {
		return nil, fmt.Errorf("%w: invalid relay terminal session", ErrInvalidInput)
	}
	rp, err := s.requireRelayConn(host)
	if err != nil {
		return nil, err
	}
	st, err := rp.conn.OpenPTY(peerlink.PTYOpenReq{
		SessionID:  remoteID,
		Cols:       cols,
		Rows:       rows,
		Yolo:       plan.Options.Yolo,
		Args:       plan.Options.Args,
		HideStatus: plan.Options.HideStatus,
		AttachOnly: plan.Options.AttachOnly,
	})
	if err != nil {
		return nil, mapRelayErr("open terminal", host, err)
	}
	return st, nil
}

func (s *Service) BuildLocalReport(ctx context.Context) (wire.Report, error) {
	if err := ctx.Err(); err != nil {
		return wire.Report{}, err
	}
	cfg, m, err := s.configAndMux()
	if err != nil {
		return wire.Report{}, err
	}
	snap, err := s.Snapshot(ctx, ListOptions{IncludeArchived: true})
	if err != nil {
		return wire.Report{}, err
	}
	hostname, _ := os.Hostname()
	harnesses := make([]string, 0, len(cfg.Harnesses))
	for _, h := range cfg.Harnesses {
		if h.Name != "" {
			harnesses = append(harnesses, h.Name)
		}
	}
	sessions := make([]wire.Session, 0, len(snap.Sessions))
	for _, sv := range snap.Sessions {
		if sv.Host != "" || strings.Contains(sv.ID, "/") {
			continue
		}
		rt := state.Runtime{
			State:       sv.State,
			Activity:    sv.Activity,
			DirExists:   sv.DirExists,
			Yolo:        sv.Yolo,
			YoloPending: sv.YoloPending,
			YoloError:   sv.YoloError,
			Waiting:     sv.Waiting,
			Done:        sv.Done,
			Failed:      sv.Failed,
			TerminalAt:  sv.TerminalAt,
			StoppedAt:   sv.StoppedAt,
		}
		sessions = append(sessions, wire.Session{
			Details:    sv.Details,
			Runtime:    rt,
			Lifecycle:  state.Lifecycle(rt),
			Ephemeral:  state.Ephemeral(sv.Parent),
			IdleSince:  sv.Last,
			LastOpened: sv.LastOpened,
		})
	}
	locs := make([]wire.Location, 0, len(snap.Locations))
	for _, lv := range snap.Locations {
		if lv.Remote || lv.Host != "" || !lv.Live {
			continue
		}
		var localAgents []string
		for _, a := range lv.Agents {
			if a != "" && !strings.Contains(a, "/") {
				localAgents = append(localAgents, a)
			}
		}
		locs = append(locs, wire.Location{
			Instance:    lv.Instance,
			SessionID:   lv.SessionID,
			Session:     lv.Session,
			WindowID:    lv.WindowID,
			Window:      lv.Window,
			DisplayName: lv.DisplayName,
			DisplayPath: lv.DisplayPath,
			ShellOnly:   lv.ShellOnly,
			Agents:      localAgents,
			Dirs:        slices.Clone(lv.Dirs),
		})
	}
	return wire.Report{
		SchemaVersion: wire.SchemaVersion,
		NodeID:        axdir.LoadOrCreateNodeID(cfg.NodeID),
		Hostname:      hostname,
		GeneratedAt:   time.Now().UTC(),
		ActiveMuxes:   slices.Clone(snap.ActiveMuxes),
		Locations:     locs,
		Sessions:      sessions,
		Capability: &wire.Capability{
			AxVersion:   build.Version,
			WireVersion: wire.SchemaVersion,
			Harnesses:   harnesses,
			OS:          runtime.GOOS,
			Shell:       cmp.Or(cfg.Shell, strings.Join(shell.Prefix(), " ")),
			Mux:         mux.BackendName(m, cfg),
			Headless:    m == nil || !m.Active(),
		},
	}, nil
}

func (s *Service) ImportForkIRLocal(ctx context.Context, req peerlink.ImportIRReq) (peerlink.ImportIRRes, error) {
	if err := ctx.Err(); err != nil {
		return peerlink.ImportIRRes{}, err
	}
	cfg, _, err := s.configAndMux()
	if err != nil {
		return peerlink.ImportIRRes{}, err
	}
	dstDir := config.ExpandHome(strings.TrimSpace(req.Dir))
	if dstDir == "" || !config.DirExists(dstDir) {
		return peerlink.ImportIRRes{}, fmt.Errorf("%w: directory does not exist: %s", ErrInvalidInput, req.Dir)
	}
	dstHarness, ok := lookupHarness(cfg.Harnesses, strings.TrimSpace(req.Harness))
	if !ok {
		return peerlink.ImportIRRes{}, fmt.Errorf("%w: unknown destination harness %q", ErrInvalidInput, req.Harness)
	}
	conv := req.Conversation
	conv.Source.Dir = dstDir
	if strings.TrimSpace(req.Name) != "" && conv.Source.Title == "" {
		conv.Source.Title = strings.TrimSpace(req.Name)
	}
	writeRes, err := convert.Write(conv, dstHarness, true)
	if err != nil {
		return peerlink.ImportIRRes{}, err
	}
	if strings.TrimSpace(req.Name) != "" {
		n := strings.TrimSpace(req.Name)
		_ = s.UpdateMeta(ctx, writeRes.ID, MetaPatch{Name: &n})
	}
	out := peerlink.ImportIRRes{
		ID:       writeRes.ID,
		Harness:  cmp.Or(writeRes.Harness, dstHarness.Name),
		Dir:      dstDir,
		Model:    strings.TrimSpace(req.Model),
		Name:     strings.TrimSpace(req.Name),
		Messages: writeRes.Messages,
		Losses:   writeRes.Losses,
		Notes:    writeRes.Notes,
	}
	if req.Launch {
		var loc *TargetLocation
		if req.Location != nil {
			loc = &TargetLocation{
				Instance:  req.Location.Instance,
				SessionID: req.Location.SessionID,
				Session:   req.Location.Session,
				WindowID:  req.Location.WindowID,
				Window:    req.Location.Window,
			}
		}
		if rErr := s.Resume(ctx, ResumeOptions{
			ID:       writeRes.ID,
			Model:    strings.TrimSpace(req.Model),
			Yolo:     req.Yolo,
			Args:     strings.TrimSpace(req.Args),
			Target:   strings.TrimSpace(req.Target),
			Location: loc,
			NoFocus:  !req.Focus,
		}); rErr != nil {
			out.LaunchError = rErr.Error()
		} else {
			out.Launched = true
		}
	}
	s.NotifyRefresh()
	return out, nil
}

func (s *Service) ExportForkIRLocal(ctx context.Context, id string) (convert.Conversation, error) {
	if err := ctx.Err(); err != nil {
		return convert.Conversation{}, err
	}
	cfg, _, err := s.configAndMux()
	if err != nil {
		return convert.Conversation{}, err
	}
	sess, _, err := s.resolveLocalSession(cfg, id)
	if err != nil {
		return convert.Conversation{}, err
	}
	srcH, _ := lookupHarness(cfg.Harnesses, sess.Harness)
	return convert.LoadForFork(cmp.Or(srcH.Format, sess.Format, sess.Harness), sess)
}

var _ io.Closer = (*MediaFile)(nil)
