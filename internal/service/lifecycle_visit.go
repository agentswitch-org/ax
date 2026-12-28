package service

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode"

	"github.com/agentswitch-org/ax/internal/adopt"
	"github.com/agentswitch-org/ax/internal/broker"
	"github.com/agentswitch-org/ax/internal/config"
	hostreg "github.com/agentswitch-org/ax/internal/hosts"
	"github.com/agentswitch-org/ax/internal/meta"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/session"
)

func validateVisitKey(row session.Session) error {
	if row.Host == "" {
		return localKey(row.ID)
	}
	key := session.Key(row)
	if host, id, peer, err := splitPeerKey(key); err != nil || !peer || host != row.Host || id != row.ID {
		return fmt.Errorf("%w: invalid peer Session key %q", ErrInvalidInput, key)
	}
	return nil
}

// RecordOpened commits a successful visit to an already verified row. Do not
// look the ID up again: a prefix, alias or peer may now name a different row.
func RecordOpened(row session.Session) error {
	if row.NonAgent || adopt.IsNonAgentID(row.ID) {
		return nil
	}
	if err := validateVisitKey(row); err != nil {
		return err
	}
	return meta.SaveOpened(session.Key(row), time.Now())
}

// LocalManaged never resolves a peer ID against a local supervisor.
func LocalManaged(row session.Session) (broker.Info, bool, error) {
	if row.Host != "" {
		return broker.Info{}, false, nil
	}
	return managedOwner(row.ID, row)
}

// FocusTerminal is for terminal handles, not saved conversations. It must
// never fall through to the resume path if the process has disappeared.
func FocusTerminal(m mux.Multiplexer, cfg config.Config, id string) error {
	if adopt.IsNonAgentID(id) {
		return adopt.FocusNonAgent(m, id, cfg.HarnessNames())
	}
	if !adopt.IsNativeID(id) {
		return fmt.Errorf("%w: invalid terminal handle", ErrInvalidInput)
	}
	return adopt.FocusNative(m, id, cfg.HarnessNames())
}

// A display association is not a route. Recheck both the journal and native
// handle: /new can replace the conversation without changing the PID.
func focusObserved(ctx context.Context, m mux.Multiplexer, cfg config.Config, row session.Session, selected OMPDisplay) error {
	indexed := session.Index(cfg)
	_, _, inv, err := DiscoverForView(ctx, m, mux.BackendName(m, cfg), indexed, cfg.HarnessNames(), nil, nil)
	if err != nil {
		return err
	}
	changed := errors.New("Session changed; refresh and select it again")
	saved, ok := indexedOMPJournal(indexed, row.File)
	if !ok || saved.ID != row.ID || inv == nil {
		return changed
	}
	fresh := ObserveOMPViews(ctx, m, inv, indexed)[row.ID]
	if fresh.NativeID == "" || fresh.NativeID != selected.NativeID || fresh.target != selected.target ||
		fresh.owner == "" || fresh.owner != selected.owner || fresh.owner != mux.DetectedName() {
		return changed
	}
	if _, managed, err := LocalManaged(saved); err != nil || managed {
		return ErrManagedChanged
	}
	return mux.FocusSession(m, inv, inv.LiveSessions[fresh.NativeID].Target())
}

// CheckVisitEndpoint checks the selected host against current configuration.
// Only unmanaged visits have a native pane to verify.
func CheckVisitEndpoint(host config.Host, row session.Session, inv *mux.Inventory) error {
	if host.Name == "" || host.Name != row.Host {
		return fmt.Errorf("unknown host %q", row.Host)
	}
	key := session.Key(row)
	if inv != nil {
		if p, found := mux.SessionPane(inv.Panes, key); found && p.Endpoint != "" && !mux.RemoteEndpointTagMatches(host, p.Endpoint, p.Cwd) {
			return fmt.Errorf("remote host endpoint for %q changed before focus", key)
		}
	}
	fresh, err := config.Load()
	if err != nil {
		return err
	}
	fresh.Hosts = hostreg.Merge(fresh.Hosts)
	current, ok := findConfiguredHost(fresh, row.Host)
	if !ok {
		return fmt.Errorf("host %q was removed from configuration", row.Host)
	}
	if row.Managed {
		if current != host {
			return fmt.Errorf("remote host endpoint for %q changed before visit", key)
		}
	} else if ep := mux.RemoteEndpointTag(host); ep != "" && !mux.RemoteEndpointTagMatches(current, ep) {
		return fmt.Errorf("remote host endpoint for %q changed before focus", key)
	}
	return nil
}

// OpenBatch is scoped to one selection. It borrows the indexed rows and takes
// at most one mux snapshot, lazily so a detached owner needs no inventory.
type OpenBatch struct {
	Config   config.Config
	Mux      mux.Multiplexer
	Sessions []session.Session
	Observed OMPViews
	Focus    bool

	seen   map[string]bool
	inv    *mux.Inventory
	invErr error
}

func (b *OpenBatch) Inventory() (*mux.Inventory, error) {
	if b.inv != nil || b.invErr != nil {
		return b.inv, b.invErr
	}
	if !hasLaunchMux(b.Mux) {
		b.inv = &mux.Inventory{}
	} else if _, ok := b.Mux.(mux.Inspector); ok {
		_, _, b.inv, b.invErr = adopt.Discover(b.Mux, b.Sessions, b.Config.HarnessNames())
	} else {
		b.inv = &mux.Inventory{Panes: b.Mux.Panes()}
	}
	if b.invErr != nil {
		b.invErr = fmt.Errorf("read Client inventory: %w", b.invErr)
	} else if b.inv == nil {
		b.invErr = ErrNoMux
	}
	return b.inv, b.invErr
}

// Target excludes the caller of an explicit attach. A locator can name the
// same terminal as its native ID; neither can be used to focus the caller.
func (b *OpenBatch) Target(row session.Session, exclude string) (string, error) {
	if b.Observed.ViewOnly(row) {
		return "", ErrObservedOnly
	}
	if row.Managed || row.ManagedRunID != "" || row.ManagedRun != nil {
		return "", ErrManagedChanged
	}
	inv, err := b.Inventory()
	if err != nil {
		return "", err
	}
	key := session.Key(row)
	if row.Host == "" && inv.LiveSessions[key].Managed {
		return "", ErrManagedChanged
	}
	if err := checkUnverified(inv, row, exclude, b.Config.Harnesses); err != nil {
		return "", err
	}
	p, ok := focusPane(row, inv)
	if !ok && !localOMP(row) {
		p, ok = mux.SessionPane(inv.Panes, key)
	}
	if !ok || exclude != "" && (p.Target() == exclude || p.Locator == exclude) {
		return "", nil
	}
	if row.Host == "" && p.Managed {
		return "", ErrManagedChanged
	}
	return p.Target(), nil
}

func checkUnverified(inv *mux.Inventory, row session.Session, exclude string, harnesses []config.Harness) error {
	key := session.Key(row)
	for _, p := range inv.Panes {
		if p.SessionID == key && p.Target() != exclude && (exclude == "" || p.Locator != exclude) {
			return nil
		}
	}
	return inv.UnverifiedSessionError(key, row.Harness, harnesses)
}

func (b *OpenBatch) FocusExisting(row session.Session, exclude string) (bool, error) {
	target, err := b.Target(row, exclude)
	if err != nil || target == "" {
		return false, err
	}
	if b.Focus {
		return true, mux.FocusSession(b.Mux, b.inv, target)
	}
	return true, nil
}

// VisitAction distinguishes a completed visit from terminal work still owed
// by the client. A managed handoff always carries the verified generation.
type VisitAction uint8

const (
	SkipVisit VisitAction = iota
	Focused
	AttachViewer
	OpenWindow
	AttachHere
)

type Visit struct {
	Row    session.Session
	Action VisitAction
	Host   config.Host
}

// Visit handles a live owner before considering any stopped resume. The row
// is the original selection, not a fresh lookup that would discard its pins.
func (b *OpenBatch) Visit(ctx context.Context, row session.Session) (Visit, error) {
	visit := Visit{Row: row}
	if err := ctx.Err(); err != nil {
		return visit, err
	}
	if err := validateVisitKey(row); err != nil {
		return visit, err
	}
	if err := b.Observed.CheckSelection(row, b.Focus); err != nil {
		return visit, err
	}
	if run := row.ManagedRun; run != nil && (row.Host != "" || run.ID != row.ID || run.Harness != row.Harness) {
		return visit, ErrManagedChanged
	}
	key := session.Key(row)
	if b.Observed.observedVisit(row) {
		if err := focusObserved(ctx, b.Mux, b.Config, row, b.Observed[row.ID]); err != nil {
			return visit, err
		}
		visit.Action = Focused
		return visit, nil
	}
	if row.NonAgent || row.LivePane != "" || adopt.IsNonAgentID(row.ID) || row.Host == "" && adopt.IsNativeID(row.ID) {
		if row.Managed || row.ManagedRunID != "" || row.ManagedRun != nil {
			return visit, ErrManagedChanged
		}
		if row.Host != "" {
			return visit, fmt.Errorf("%w: cannot focus a peer terminal locally", ErrInvalidInput)
		}
		if !b.Focus {
			return visit, nil
		}
		visit.Action = Focused
		if row.NonAgent != adopt.IsNonAgentID(row.ID) {
			return visit, fmt.Errorf("%w: terminal identity changed", ErrInvalidInput)
		}
		return visit, FocusTerminal(b.Mux, b.Config, row.ID)
	}
	if row.Host == "" {
		// Never replace an exact selection with newer generation data.
		// A unique prefix, however, must acquire the full row and its pins.
		match, err := matchSession(b.Sessions, row.ID, session.Key)
		if err != nil && !errors.Is(err, ErrNotFound) {
			return visit, err
		}
		if match != nil && match.ID != row.ID {
			if row.Managed || row.ManagedRunID != "" || row.ManagedRun != nil {
				return visit, ErrManagedChanged
			}
			row, key = *match, match.ID
			visit.Row = row
			if b.Observed.ViewOnly(row) || row.NonAgent || row.LivePane != "" || adopt.IsNativeID(key) || adopt.IsNonAgentID(key) {
				return visit, fmt.Errorf("%w: select the exact terminal", ErrInvalidInput)
			}
		}
	}
	if !b.Focus {
		if b.seen[key] {
			return visit, nil
		}
		if b.seen == nil {
			b.seen = make(map[string]bool)
		}
		b.seen[key] = true
	}
	// Managed visits never need a native Target. Only a single foreground
	// selection can take over this terminal. Do not export client metadata.
	if row.Host != "" {
		if row.Managed != (row.ManagedRunID != "") || len(row.ManagedRunID) > 128 || strings.IndexFunc(row.ManagedRunID, unicode.IsControl) >= 0 {
			return visit, ErrManagedChanged
		}
		visit.Host, _ = findConfiguredHost(b.Config, row.Host)
		if row.Managed {
			if !b.Focus {
				return visit, nil
			}
			if err := CheckVisitEndpoint(visit.Host, row, nil); err != nil {
				return visit, err
			}
			visit.Action = AttachViewer
			return visit, nil
		}
	} else if info, managed, err := LocalManaged(row); err != nil {
		return visit, err
	} else if managed {
		visit.Row.Managed, visit.Row.ManagedRunID, visit.Row.ManagedRun = true, info.RunID, nil
		if b.Focus {
			visit.Action = AttachViewer
		}
		return visit, nil
	}
	if row.Host != "" {
		inv, err := b.Inventory()
		if err != nil {
			return visit, err
		}
		if err := CheckVisitEndpoint(visit.Host, row, inv); err != nil {
			return visit, err
		}
	}
	if found, err := b.FocusExisting(row, ""); err != nil {
		return visit, err
	} else if found {
		visit.Action = Focused
		return visit, nil
	}
	visit.Action = AttachHere
	if hasLaunchMux(b.Mux) {
		visit.Action = OpenWindow
	}
	return visit, nil
}
