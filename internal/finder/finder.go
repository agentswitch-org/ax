package finder

import (
	"context"
	"errors"
	"slices"

	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/models"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/service"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/state"
	"github.com/agentswitch-org/ax/internal/view"
)

var ErrNoSessions = errors.New("no sessions found")

type Finder interface {
	// Pick keeps the current view when the chosen action returns context.Canceled.
	Pick(View, func(Choice) error) error
	Choose(prompt, header string, items, expect []string) (item, key string, err error)
	ChooseDir(prompt, header string, browse func(query string) []string, expect []string) (item, key string, err error)
	Prompt(label, initial string) (string, error)
	PromptPath(header, prefix string) (string, error)
}

type RemoteLocation struct {
	mux.LocationRecord
	Host      string
	Mux       string
	ShellOnly bool
}

type RestoreItem struct {
	SessionID      string
	Harness        string
	Title          string
	Target         string
	TargetLoc      mux.Location
	PaneID         string
	PaneIndex      int
	Action         string
	Yolo           bool
	Subagent       bool
	Parent         string
	InPlace        bool
	Inferred       bool
	PriorInstance  string
	RemoteEndpoint string
	Reason         string
}

type RestoreSummary struct {
	Items   []RestoreItem
	Skipped int
}

type View struct {
	Targets          *service.CatalogTargets
	OMPViews         service.OMPViews
	Inventory        *mux.Inventory
	InventoryErr     error
	Err              error
	Config           config.Config
	Models           models.DB
	Sessions         []session.Session
	Meta             map[string]view.RowMeta
	RemoteState      map[string]state.Runtime
	RemoteLocations  []RemoteLocation
	Hosts            []view.HostStatus
	RestorePlan      RestoreSummary
	OnKill           func([]session.Session) error
	CodexPermissions func(config.Harness, session.Session, string) (bool, error) // empty mode probes without changing anything
	OnArchive        func([]ArchiveChange) map[string]error
	OnPlace          func(config.Config, []session.Session, []session.Session, mux.Location) (mux.Location, map[string]error)
	OnOpenWindows    func(config.Config, []session.Session, []session.Session, map[string]mux.Location) (int, error)
	OnRestore        func([]RestoreItem) (restored int, failed int, err error)
	OnDismissRestore func() error
	PlanRestore      func(config.Config, []session.Session, map[string]string, *mux.Inventory) RestoreSummary
	RemoteRename     func(host config.Host, id, name string) error
	RemotePreview    func(session.Session) []string
	RemoteSearch     func(query string) map[string]bool
	AXQL             func(ctx context.Context, req service.AXQLRequest, allowWrite bool) (service.AXQLResponse, error)
	Reindex          func() HostUpdate
	ReindexLocal     func() HostUpdate // reindex local changes without polling peers
	Load             func() View
	HostUpdates      <-chan HostUpdate
}

type ArchiveChange struct {
	Session  session.Session
	Archived bool
}

type HostUpdate struct {
	Targets                *service.CatalogTargets
	OMPViews               service.OMPViews
	Inventory              *mux.Inventory
	InventoryErr           error
	locationRevision       int
	metadataApplied        bool
	rememberedLocations    map[string]mux.LocationRecord
	rememberedLocationsErr error
	Err                    error
	Meta                   map[string]view.RowMeta
	Sessions               []session.Session
	Config                 config.Config
	RemoteState            map[string]state.Runtime
	RemoteLocations        []RemoteLocation
	Hosts                  []view.HostStatus
	RestorePlan            RestoreSummary
	hasRestorePlan         bool
}

// WithRestorePlan tags a HostUpdate with a refreshed restore plan so picker
// reindexes update or clear the restore prompt without clobbering it on host-only ticks.
func (u HostUpdate) WithRestorePlan(plan RestoreSummary) HostUpdate {
	// Observed writers veto a duplicate resume, never attest a placement.
	plan.Items = slices.DeleteFunc(plan.Items, func(item RestoreItem) bool {
		return u.OMPViews[item.SessionID].NativeID != "" || u.Meta[item.SessionID].ManagedRunID != ""
	})
	u.RestorePlan = plan
	u.hasRestorePlan = true
	return u
}

const NewTargetLabel = "New Location"

type Choice struct {
	OMPViews        service.OMPViews
	NewLocation     mux.Location
	ClosedLaunch    *mux.ClosedLaunch
	NewTarget       bool // run the same two-field form as the harness menu
	TargetOwners    []mux.Location
	ResumeLocations map[string]mux.Location
	Picked          []session.Session
	Fork            bool
	New             bool
	NewArgs         bool
	WithArgs        bool
	Permissions     string // "on" or "off", never inferred from a missing indicator
	OwnerPID        int
	OwnerStart      string
	Config          config.Config
	Hosts           []view.HostStatus
	Sessions        []session.Session
}

func New(m mux.Multiplexer, popupVim bool) Finder { return &tui{mx: m, popupVim: popupVim} }

type tui struct {
	popupVim  bool
	mx        mux.Multiplexer
	lastFrame []string
}

func (t *tui) Pick(v View, act func(Choice) error) error {
	if v.Load == nil && v.Inventory == nil && len(v.Sessions) == 0 {
		return nil
	}
	p := &picker{View: v, mx: t.mx, hostMux: mux.DetectedName()}
	return p.run(func(choice Choice) error {
		t.lastFrame = p.frameLines()
		defer func() { t.lastFrame = nil }()
		return act(choice)
	})
}

func (t *tui) Choose(prompt, header string, items, expect []string) (string, string, error) {
	return runChoose(prompt, header, items, nil, expect, t.lastFrame, t.popupVim)
}

func (t *tui) ChooseDir(prompt, header string, browse func(string) []string, expect []string) (string, string, error) {
	return runChoose(prompt, header, nil, browse, expect, t.lastFrame, t.popupVim)
}

func (t *tui) Prompt(label, initial string) (string, error) {
	return runPrompt(label, "❯ ", initial, t.lastFrame)
}

func (t *tui) PromptPath(header, prefix string) (string, error) {
	return runPrompt(header, prefix, "", t.lastFrame)
}
