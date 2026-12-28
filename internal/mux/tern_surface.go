package mux

import (
	"bytes"
	"context"
	"errors"
	"os/exec"
	"time"
	"unicode/utf8"
)

// ReadTernSurface handles explicit unlinked omp pane reads only. Keep this
// separate from ReadScreen: discovery and status must never scan a document.
func ReadTernSurface(ctx context.Context, m Multiplexer, p Pane) (text string, handled bool, err error) {
	if !IsOMPPane(p) || p.SessionID != "" || p.SessionVerified {
		return "", false, nil
	}
	if c, ok := m.(*compositeMux); ok {
		owner, id, _ := unwrapComposite(p.ID)
		locOwner, loc, _ := unwrapCompositeLocation(p.Location)
		if owner != "tern" && locOwner != "tern" {
			return "", false, nil
		}
		member, found := c.memberByName("tern")
		if !found || owner != "tern" || locOwner != owner {
			return "", true, errors.New("Tern pane and Location do not match")
		}
		m, p.ID, p.Location = member.backend, id, loc
	}
	t, direct := m.(ternMux)
	probe, probed := m.(*probedTern)
	if !direct && !probed {
		return "", false, nil
	}
	if p.Dead || p.PID <= 0 || !p.Location.IsTarget() || p.Location.Instance == "" {
		return "", true, errors.New("no live Tern pane owner")
	}
	ctx, cancel := context.WithTimeout(ctx, muxCmdTimeout)
	defer cancel()
	// The native pane key pins the foreground group and window generation.
	// Recheck both, and the exact parent/tab, on either side of every read.
	check := func() (string, error) {
		if probed {
			w, err := probe.resolveWindow(ctx, p.Location.Instance)
			if err != nil {
				return "", err
			}
			t = w
		}
		s, err := t.snapshotContext(ctx)
		if err != nil {
			return "", err
		}
		loc, b, err := s.find(p.ID)
		if err != nil || loc.Instance != p.Location.Instance || loc.SessionID != p.Location.SessionID || loc.WindowID != p.Location.WindowID {
			return "", errors.New("Tern block or Location changed during capture")
		}
		block := ternID(b.ID)
		if t.foregroundGroup(ctx, block) != p.PID {
			return "", errors.New("Tern foreground changed during capture")
		}
		if inst, err := t.instance(); err != nil || inst != loc.Instance {
			return "", errors.New("Tern daemon changed during capture")
		}
		return block, nil
	}
	block, err := check()
	if err != nil {
		return "", true, err
	}
	// Text --surfaces includes the main region, not the dock (draft) or layer.
	// Older Tern builds reject the flag; retain their normal grid capture.
	for _, args := range [][]string{{block, "--surfaces"}, {block}} {
		cmd, err := t.command(ctx, "capture", args...)
		if err != nil {
			return "", true, err
		}
		var out ternScreenTail
		cmd.Stdout = &out
		cmd.WaitDelay = 250 * time.Millisecond
		runErr := cmd.Run()
		if ctx.Err() != nil {
			return "", true, ctx.Err()
		}
		if _, err := check(); err != nil {
			return "", true, err
		}
		if runErr == nil {
			data := bytes.TrimSpace(out.buf.Bytes())
			for len(data) > 0 && !utf8.RuneStart(data[0]) {
				data = data[1:]
			}
			if len(data) == 0 {
				return "", true, errors.New("no readable Tern screen; this pane is not linked to a Session")
			}
			return string(data), true, nil
		}
		if _, rejected := runErr.(*exec.ExitError); !rejected {
			return "", true, runErr
		}
	}
	return "", true, errors.New("Tern could not capture this pane")
}

// A surface can be the entire document. Drain stdout but retain only its
// newest bytes, including when the document is a single very long line.
const ternScreenBytes = 64 << 10

type ternScreenTail struct{ buf bytes.Buffer }

func (t *ternScreenTail) Write(p []byte) (int, error) {
	n := len(p)
	if n >= ternScreenBytes {
		t.buf.Reset()
		p = p[n-ternScreenBytes:]
	} else if drop := t.buf.Len() + n - ternScreenBytes; drop > 0 {
		t.buf.Next(drop)
	}
	t.buf.Write(p)
	return n, nil
}
