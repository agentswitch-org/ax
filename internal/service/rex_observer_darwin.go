package service

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"syscall"
	"time"

	"github.com/agentswitch-org/ax/internal/adopt"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/live"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/google/uuid"
)

// A native handle alone can survive PID reuse or a moved block. Pin the
// original Target, process birth and indexed journal across the Rex re-exec.
func ternObserverSource(p mux.Pane, row session.Session) string {
	started := live.ProcessStartedAt(p.PID)
	info, err := os.Lstat(row.File)
	if err != nil || !info.Mode().IsRegular() || started.IsZero() {
		return ""
	}
	st := info.Sys().(*syscall.Stat_t)
	key := fmt.Sprintf("%s\x00%s\x00%d\x00%d\x00%s\x00%s\x00%d:%d", p.Location.Key(), p.ID, p.PID, started.UnixNano(), row.Dir, row.File, st.Dev, st.Ino)
	return fmt.Sprintf("%x", sha256.Sum256([]byte(key)))
}

var errObserverChanged = errors.New("Tern Session changed or ended; refresh the picker before observing again")

// WatchTernOMP is an explicit read-only action, never a Session visit.
func WatchTernOMP(ctx context.Context, id string) error {
	if uuid.Validate(id) != nil || mux.DetectedName() != "rex" {
		return errors.New("run ax read --watch-tern with a full local OMP UUID inside Rex")
	}
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	if mux.EffectiveMuxName(cfg) != "composite" {
		return errors.New("enable both Rex and Tern with muxes = [\"rex\", \"tern\"]")
	}
	m := mux.NewForConfig(cfg)
	// Rebuild the inventory as well as the journal proof under the placement
	// lock. A competing writer may have appeared since the initial lookup.
	observe := func() (*mux.Inventory, string, string, error) {
		c := indexCatalog(cfg, m, session.Index)
		c.Discover(ctx, cfg, m)
		if c.InventoryErr != nil {
			return nil, "", "", c.InventoryErr
		}
		v := c.OMPViews[id]
		if v.owner != "tern" || v.NativeID == "" {
			return nil, "", "", errObserverChanged
		}
		for _, row := range c.Sessions {
			if row.Host != "" || row.ID != id {
				continue
			}
			if _, managed, err := LocalManaged(row); err != nil || managed {
				return nil, "", "", ErrManagedChanged
			}
			source := ternObserverSource(c.Inventory.LiveSessions[v.NativeID], row)
			if source != "" {
				return c.Inventory, v.NativeID, source, nil
			}
		}
		return nil, "", "", errObserverChanged
	}
	inv, native, source, err := observe()
	if err != nil {
		return err
	}
	return mux.VisitRexObserver(m, inv, id, native, source, func() error {
		_, current, pin, err := observe()
		if err != nil {
			return err
		}
		if current != native || pin != source {
			return errObserverChanged
		}
		return nil
	})
}

// ServeTernObserver has no input channel. Resolve the exact native handle
// again in the child, without accepting a path or a command from argv.
func ServeTernObserver(ctx context.Context, args []string, out io.Writer) error {
	if len(args) != 3 || uuid.Validate(args[0]) != nil || !adopt.IsNativeID(args[1]) || args[2] == "" || mux.DetectedName() != "rex" {
		return ErrInvalidInput
	}
	id, native, source := args[0], args[1], args[2]
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	m := mux.NewForConfig(cfg)
	indexed := session.Index(cfg)
	inv := mux.TernOMPReadInventory(ctx, m, "")
	p, err := adopt.NativePane(inv, native, cfg.HarnessNames())
	if err != nil || !eligibleOMPView(native, p) {
		return errObserverChanged
	}
	for _, row := range indexed {
		if row.Host != "" || row.ID != id {
			continue
		}
		saved, ok := indexedOMPJournal(indexed, row.File)
		if !ok || !sameCleanPath(saved.Dir, p.Cwd) || ternObserverSource(p, saved) != source {
			return errObserverChanged
		}
		return followTernJournal(ctx, m, p, saved, source, out)
	}
	return errObserverChanged
}

func followTernJournal(ctx context.Context, m mux.Multiplexer, p mux.Pane, row session.Session, source string, out io.Writer) error {
	id := row.ID
	indexed := []session.Session{row}
	if _, err := fmt.Fprintf(out, "Read-only OMP · %s · Tern owns this Session · Ctrl-C to close\n", id); err != nil {
		return err
	}
	var cursor int
	var offset, size int64
	var checked time.Time
	tick := time.NewTicker(350 * time.Millisecond)
	defer tick.Stop()
	for {
		info, err := os.Lstat(row.File)
		if err != nil || info.Size() < offset {
			return errObserverChanged
		}
		// Avoid running native foreground probes on every idle tick. The
		// same two-sided proof gates both initial history and every append.
		if info.Size() != size || time.Since(checked) >= 3*time.Second {
			var history []session.Turn
			var turns []session.NormTurn
			saved, _, ok := withTernOMPJournal(ctx, m, p, indexed, func(pinned session.Session) {
				if pinned.ID != id {
					return
				}
				if checked.IsZero() {
					history, offset, err = session.RecentJSONLText("omp", pinned.File, 24)
				} else if info.Size() != size {
					// Use ax read --follow's incremental decoder, not its
					// coalesced, truncated event previews or a reopened path.
					turns, cursor, offset = session.TurnsFromOffset("omp", pinned.File, cursor, offset)
				}
			})
			if !ok || saved.ID != id || ternObserverSource(p, saved) != source {
				return errObserverChanged
			}
			if _, managed, err := LocalManaged(saved); err != nil || managed {
				return ErrManagedChanged
			}
			if err != nil {
				return err
			}
			checked, size = time.Now(), info.Size()
			for _, turn := range history {
				if err := writeObserverTurn(out, turn.Role, turn.Text); err != nil {
					return err
				}
			}
			for _, turn := range turns {
				if err := writeObserverTurn(out, turn.Role, turn.Text); err != nil {
					return err
				}
			}
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-tick.C:
		}
	}
}

func writeObserverTurn(out io.Writer, role, text string) error {
	if text == "" || role != "user" && role != "assistant" && role != "error" {
		return nil
	}
	const limit = 8 << 10
	text = eventText(text, 0)
	if len(text) > limit {
		text = strings.ToValidUTF8(text[:limit], "") + " … [truncated]"
	}
	_, err := fmt.Fprintf(out, "\n[%s] %s\n", role, text)
	return err
}
