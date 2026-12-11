package finder

import (
	"errors"

	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/models"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/state"
	"github.com/agentswitch-org/ax/internal/view"
)

var ErrNoSessions = errors.New("no sessions found")

type Finder interface {
	Pick(View) (Choice, error)
	Choose(prompt, header string, items, expect []string) (item, key string, err error)
	ChooseDir(prompt, header string, browse func(query string) []string, expect []string) (item, key string, err error)
	Prompt(label, initial string) (string, error)
}

type View struct {
	Err           error
	Config        config.Config
	Models        models.DB
	Sessions      []session.Session
	Meta          map[string]view.RowMeta
	RemoteState   map[string]state.Runtime
	Hosts         []view.HostStatus
	OnKill        func([]session.Session) error
	OnArchive     func([]ArchiveChange) map[string]error
	OnOpenWindows func(config.Config, []session.Session, []session.Session) (int, error)
	RemotePreview func(session.Session) []string
	RemoteSearch  func(query string) map[string]bool
	Reindex       func() HostUpdate
	Load          func() View
	HostUpdates   <-chan HostUpdate
}

type ArchiveChange struct {
	Session  session.Session
	Archived bool
}

type HostUpdate struct {
	Err         error
	Meta        map[string]view.RowMeta
	Sessions    []session.Session
	Config      config.Config
	RemoteState map[string]state.Runtime
	Hosts       []view.HostStatus
}

type Choice struct {
	Picked   []session.Session
	New      bool
	NewArgs  bool
	WithArgs bool
	Config   config.Config
	Hosts    []view.HostStatus
	Sessions []session.Session
}

func New(m mux.Multiplexer, popupVim bool) Finder { return &tui{mx: m, popupVim: popupVim} }

type tui struct {
	popupVim  bool
	mx        mux.Multiplexer
	lastFrame []string
}

func (t *tui) Pick(v View) (Choice, error) {
	if v.Load == nil && len(v.Sessions) == 0 {
		return Choice{}, nil
	}
	p := &picker{View: v, mx: t.mx}
	choice, err := p.run()
	if p.sc != nil {
		t.lastFrame = p.frameLines()
	}
	return choice, err
}

func (t *tui) Choose(prompt, header string, items, expect []string) (string, string, error) {
	return runChoose(prompt, header, items, nil, expect, t.lastFrame, t.popupVim)
}

func (t *tui) ChooseDir(prompt, header string, browse func(string) []string, expect []string) (string, string, error) {
	return runChoose(prompt, header, nil, browse, expect, t.lastFrame, t.popupVim)
}

func (t *tui) Prompt(label, initial string) (string, error) {
	return runPrompt(label, initial)
}
