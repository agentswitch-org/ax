package service

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/agentswitch-org/ax/internal/adopt"
	"github.com/agentswitch-org/ax/internal/axdir"
	"github.com/agentswitch-org/ax/internal/broker"
	"github.com/agentswitch-org/ax/internal/config"
	hostreg "github.com/agentswitch-org/ax/internal/hosts"
	"github.com/agentswitch-org/ax/internal/meta"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/state"
	"github.com/agentswitch-org/ax/internal/wire"
	"github.com/google/uuid"
)

func agentRow(row session.Session) error {
	if row.NonAgent || adopt.IsNonAgentID(row.ID) {
		return fmt.Errorf("%w: non-agent pane is not an agent Session", ErrInvalidInput)
	}
	if row.Host != "" {
		if !validPeerSessionID(row.ID) {
			return fmt.Errorf("%w: invalid peer Session key", ErrInvalidInput)
		}
		return nil
	}
	return localKey(row.ID)
}

// EditSelectedMeta applies a picker selection to its private catalog, not a
// new prefix search. Reconcile native handles once per batch: a prompt can
// outlive the process or conversation even if the pane ID stays the same.
func (c Catalog) EditSelectedMeta(cfg config.Config, m mux.Multiplexer, selected []session.Session, patch MetaPatch) (bool, error) {
	targets := make(map[string]*session.Session, len(selected))
	needsInventory := false
	for i := range selected {
		row := &selected[i]
		if row.Host == "" {
			targets[row.ID] = row
			needsInventory = needsInventory || row.LivePane != ""
		}
	}
	var inv *mux.Inventory
	var discoverErr error
	if needsInventory {
		_, _, inv, discoverErr = adopt.Discover(m, c.Sessions, cfg.HarnessNames())
		if discoverErr == nil && (inv == nil || c.Inventory == nil || inv.ScopeSignature() != c.Inventory.ScopeSignature()) {
			discoverErr = errors.New("Client changed; refresh Sessions")
		}
	}
	changed := false
	var failed []error
	for i := range c.Sessions {
		row := &c.Sessions[i]
		pin := targets[row.ID]
		if row.Host != "" || pin == nil {
			continue
		}
		if pin.LivePane != row.LivePane || pin.ArchiveOwner != row.ArchiveOwner || pin.NonAgent != row.NonAgent {
			failed = append(failed, fmt.Errorf("save %s: Session changed; refresh Sessions", row.ID))
			continue
		}
		var native mux.Pane
		if row.LivePane != "" {
			if discoverErr != nil {
				failed = append(failed, fmt.Errorf("save %s: %w", row.ID, discoverErr))
				continue
			}
			original := c.Inventory.LiveSessions[row.ID]
			native = inv.LiveSessions[row.ID]
			if native.Target() != row.LivePane || !adopt.SameNativeObservation(*pin, native) || native.Dead ||
				original.Location.Key() != native.Location.Key() || original.SessionVerified != native.SessionVerified {
				failed = append(failed, fmt.Errorf("save %s: pane identity changed; refresh Sessions", row.ID))
				continue
			}
		}
		saved, err := UpdateLocalMeta(*row, native, patch)
		if err != nil {
			failed = append(failed, fmt.Errorf("save %s: %w", row.ID, err))
			continue
		}
		row.Name, row.Group, row.Labels = cmp.Or(saved.Name, row.Name), saved.Group, saved.Labels
		changed = true
	}
	return changed, errors.Join(failed...)
}

// UpdateLocalMeta takes an exact, already selected row, not a prefix. Return
// the actual read-modify-write result so a stale picker can't undo other edits.
func UpdateLocalMeta(row session.Session, native mux.Pane, patch MetaPatch) (meta.Meta, error) {
	if err := agentRow(row); err != nil {
		return meta.Meta{}, err
	}
	if row.Host != "" {
		return meta.Meta{}, fmt.Errorf("%w: cannot edit a peer locally", ErrInvalidInput)
	}
	id := row.ID
	if row.LivePane != "" {
		if patch.Archived != nil && !adopt.IsNativeID(id) || native.Target() != "" && native.Target() != row.LivePane {
			return meta.Meta{}, errors.New("pane identity changed; refresh Sessions")
		}
		// A launch UUID may precede the first transcript. Archive visibility,
		// unlike a name, always belongs to the selected pane generation.
		if patch.Archived == nil && native.SessionVerified && len(native.SessionID) == 36 && uuid.Validate(native.SessionID) == nil {
			id = native.SessionID
		}
	}
	if err := axdir.ValidateSessionID(id); err != nil {
		return meta.Meta{}, fmt.Errorf("%w: %v", ErrInvalidInput, err)
	}
	var saved meta.Meta
	err := meta.Update(id, func(m *meta.Meta) {
		if patch.Name != nil {
			m.Name = *patch.Name
		}
		if patch.Group != nil {
			m.Group = *patch.Group
		}
		for _, label := range patch.AddLabels {
			m.Labels = session.EditLabels(m.Labels, label)
		}
		for _, label := range patch.RemoveLabels {
			m.Labels = session.EditLabels(m.Labels, "-"+label)
		}
		if patch.Archived != nil {
			m.SetArchive(*patch.Archived, row.ArchiveOwner)
		}
		saved = *m
	})
	return saved, err
}

// A prompt or confirmation can outlive the configuration that supplied a row.
func selectedHost(cfg config.Config, expected config.Host) error {
	if current, ok := findConfiguredHost(cfg, expected.Name); !ok || expected.Name == "" || current != expected {
		return errors.New("host changed; refresh Sessions and try again")
	}
	return nil
}

func UpdateSelectedPeerMeta(ctx context.Context, host config.Host, id string, patch MetaPatch) error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	cfg.Hosts = hostreg.Merge(cfg.Hosts)
	if err := selectedHost(cfg, host); err != nil {
		return err
	}
	return UpdatePeerMeta(ctx, cfg, host.Name, id, patch)
}

type ArchiveChange struct {
	Session  session.Session
	Archived bool
}

func ArchiveSessions(ctx context.Context, hosts map[string]config.Host, changes []ArchiveChange) map[string]error {
	failed := map[string]error{}
	batches := peerBatches{}
	for i := range changes {
		change := &changes[i]
		row := change.Session
		if row.Host == "" {
			if _, err := UpdateLocalMeta(row, mux.Pane{}, MetaPatch{Archived: &change.Archived}); err != nil {
				failed[row.ID] = err
			}
			continue
		}
		verb := "unarchive"
		if change.Archived {
			verb = "archive"
		}
		batches.add(&change.Session, verb, failed)
	}
	if len(batches) != 0 {
		cfg, err := config.Load()
		batches.apply(ctx, hosts, failed, cfg, err)
	}
	return failed
}

// A selected Session, unlike a newly resolved CLI ID, must not cross from a
// pane to a supervisor or vice versa while a confirmation is on screen.
func selectedOwner(row session.Session) (broker.Info, bool, error) {
	info, managed, err := managedOwner(row.ID, row)
	if err != nil || managed != row.Managed || !managed && (row.ManagedRun != nil || row.ManagedRunID != "") ||
		managed && row.ManagedRun == nil && row.ManagedRunID == "" {
		return broker.Info{}, false, ErrManagedChanged
	}
	return info, managed, nil
}

// CLI batches resolve prefixes once, then act on exact local identities. An
// unsaved ID still needs live owner evidence at the point of mutation.
func localEditRow(rows []session.Session, id string) (session.Session, error) {
	if err := localKey(id); err != nil {
		return session.Session{}, err
	}
	row, err := matchExactSession(rows, id, session.Key)
	if err != nil {
		return session.Session{Details: session.Details{ID: id}}, err
	}
	return *row, nil
}

func uniqueEditPane(inv *mux.Inventory, id string) error {
	var owner string
	for _, p := range inv.Panes {
		if p.SessionID != id || p.Dead || p.Shell() || p.ID == "" {
			continue
		}
		if owner != "" && owner != p.ID {
			return fmt.Errorf("%w: multiple panes for Session %q", ErrAmbiguousID, id)
		}
		owner = p.ID
	}
	return nil
}

// KillLocal uses the CLI's existing index, including direct launches that
// have not written a transcript yet. It never resolves a peer or a new prefix.
func (s *Service) KillLocal(ctx context.Context, cfg config.Config, rows []session.Session, id string) error {
	row, err := localEditRow(rows, id)
	if err != nil && (!errors.Is(err, ErrNotFound) || row.ID == "") {
		return err
	}
	if err := agentRow(row); err != nil {
		return err
	}
	return s.killResolved(ctx, cfg, s.fixedMux, row, rows, killPolicy{missing: err, cli: true})
}

// KillSelected keeps the selected run pins. The shared index is for pane
// reconciliation only, never to resolve a selected ID as a new prefix.
func (s *Service) KillSelected(ctx context.Context, hosts map[string]config.Host, picked []session.Session) map[string]error {
	failed := map[string]error{}
	batches := peerBatches{}
	cfg, loadErr := s.LocalConfig()
	var m mux.Multiplexer
	var rows []session.Session
	var index sync.Once
	seen := make(map[string]bool, len(picked))
	for i := range picked {
		row := &picked[i]
		key := session.Key(*row)
		if seen[key] {
			continue
		}
		seen[key] = true
		if row.ObservedOnly {
			failed[key] = ErrObservedOnly
			continue
		}
		if row.LivePane != "" {
			failed[key] = errors.New("this action requires a saved session")
			continue
		}
		if row.Host != "" {
			batches.add(row, "kill", failed)
			continue
		}
		if err := agentRow(*row); err != nil {
			failed[key] = err
			continue
		}
		if loadErr != nil {
			failed[row.ID] = loadErr
			continue
		}
		if !row.Managed {
			index.Do(func() {
				m = mux.ProbeForInventory(s.fixedMux, cfg)
				rows = s.indexFn(cfg)
			})
		}
		if err := s.killResolved(ctx, cfg, m, *row, rows, killPolicy{}); err != nil {
			failed[row.ID] = err
		}
	}
	batches.apply(ctx, hosts, failed, cfg, loadErr)
	return failed
}

type peerBatch struct{ host, verb string }
type peerBatches map[peerBatch][]*session.Session

func (b peerBatches) add(row *session.Session, verb string, failed map[string]error) {
	if err := agentRow(*row); err != nil {
		failed[session.Key(*row)] = err
		return
	}
	key := peerBatch{row.Host, verb}
	b[key] = append(b[key], row)
}

// Reject already changed selections before dispatch. The owning service
// still checks the selected generation under its lock.
func peerRuns(ctx context.Context, cfg config.Config, host config.Host) (map[string]string, error) {
	report, err := defaultFetchPeer(ctx, host)
	if err != nil {
		return nil, peerExecErr("verify managed Session", host.Name, err)
	}
	if report.SchemaVersion < wire.MinSchemaVersion || report.SchemaVersion > wire.SchemaVersion {
		return nil, ErrManagedChanged
	}
	_ = RecordHostReport(cfg, host, report, time.Now())
	runs := make(map[string]string, len(report.Sessions))
	for _, row := range report.Sessions {
		if _, duplicate := runs[row.ID]; duplicate || !row.Managed || row.State != state.Live {
			runs[row.ID] = ""
		} else {
			runs[row.ID] = row.ManagedRunID
		}
	}
	return runs, nil
}

func (b peerBatches) apply(ctx context.Context, hosts map[string]config.Host, failed map[string]error, cfg config.Config, loadErr error) {
	if len(b) == 0 {
		return
	}
	cfg.Hosts = hostreg.Merge(cfg.Hosts)
	var mu sync.Mutex
	var wg sync.WaitGroup
	for batch, rows := range b {
		wg.Go(func() {
			fail := func(id string, err error) {
				mu.Lock()
				failed[batch.host+"/"+id] = err
				mu.Unlock()
			}
			h, ok := hosts[batch.host]
			err := loadErr
			if !ok || h.Name != batch.host {
				err = fmt.Errorf("unknown host %q", batch.host)
			} else if err == nil {
				err = selectedHost(cfg, h)
			}
			if err != nil {
				for _, row := range rows {
					fail(row.ID, err)
				}
				return
			}
			// Only archive state is idempotent. A lost kill reply may mean
			// the original owner stopped and a replacement is already live.
			if batch.verb != "kill" && len(rows) > 1 {
				ids := make([]string, len(rows))
				for i, row := range rows {
					ids[i] = row.ID
				}
				if err := editPeer(ctx, h, batch.verb, ids, 20*time.Second); err == nil {
					return
				}
			}
			var runs map[string]string
			if batch.verb == "kill" && slices.ContainsFunc(rows, func(row *session.Session) bool { return row.Managed }) {
				runs, err = peerRuns(ctx, cfg, h)
			}
			for _, row := range rows {
				if batch.verb == "kill" && row.Managed {
					if err != nil {
						fail(row.ID, err)
						continue
					}
					if row.ManagedRunID == "" || runs[row.ID] != row.ManagedRunID {
						fail(row.ID, ErrManagedChanged)
						continue
					}
					if err := sshRunControl(ctx, h, RunControl{SessionID: row.ID, RunID: row.ManagedRunID, Action: "stop"}); err != nil {
						fail(row.ID, err)
					}
					continue
				}
				if err := editPeer(ctx, h, batch.verb, []string{row.ID}, 20*time.Second); err != nil {
					fail(row.ID, err)
				}
			}
		})
	}
	wg.Wait()
}

func editPeer(ctx context.Context, host config.Host, verb string, ids []string, timeout time.Duration) error {
	args := []string{verb}
	action := "kill peer Session"
	if verb != "kill" {
		action = "update peer Session archive state"
	}
	if verb == "archive" {
		args = append(args, "--force")
	}
	_, err := runSSHPeerAction(ctx, host, timeout, action, append(args, ids...)...)
	return err
}
