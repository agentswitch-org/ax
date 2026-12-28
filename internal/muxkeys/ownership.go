package muxkeys

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"

	"github.com/agentswitch-org/ax/internal/axdir"
)

type keyValues map[string]any
type ownedValue struct{ Before, After any }
type ownership map[string]ownedValue

func sameValue(a, b any) bool {
	x, err := json.Marshal(a)
	y, other := json.Marshal(b)
	return err == nil && other == nil && bytes.Equal(x, y)
}

func putValue(values keyValues, key string, value any) {
	if value == nil {
		delete(values, key)
	} else {
		values[key] = value
	}
}

func changedKeys(a, b keyValues) []string {
	keys := maps.Clone(a)
	if keys == nil {
		keys = keyValues{}
	}
	maps.Copy(keys, b)
	for k := range keys {
		if sameValue(a[k], b[k]) {
			delete(keys, k)
		}
	}
	return slices.Sorted(maps.Keys(keys))
}

func reconcile(current keyValues, previous ownership, launcher bool, apply func(keyValues) error) (keyValues, ownership, error) {
	base := maps.Clone(current)
	if !launcher {
		for k, v := range previous {
			if sameValue(current[k], v.After) {
				putValue(base, k, v.Before)
			}
		}
	}
	next := maps.Clone(base)
	if err := apply(next); err != nil {
		return nil, nil, err
	}
	owned := ownership{}
	if launcher {
		maps.Copy(owned, previous)
	}
	for _, k := range changedKeys(base, next) {
		if last, ok := previous[k]; ok && !sameValue(current[k], last.After) {
			return nil, nil, fmt.Errorf("%s was edited after ax applied it; resolve the conflict in the destination keymap", k)
		}
		owned[k] = ownedValue{base[k], next[k]}
	}
	return next, owned, nil
}

type receipt struct {
	Owned         ownership
	Pending       ownership `json:",omitempty"`
	Before, After string    `json:",omitempty"`
}

type keymapEdit func([]byte, ownership) ([]byte, ownership, error)

func xdgConfigPath(parts ...string) (string, error) {
	base := os.Getenv("XDG_CONFIG_HOME")
	if base == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		base = filepath.Join(home, ".config")
	}
	return filepath.Join(append([]string{base}, parts...)...), nil
}

func validateWithTempFile(dir, pattern string, data []byte, check func(path string) error) error {
	f, err := os.CreateTemp(dir, pattern)
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, writeErr := f.Write(data)
	if err := errors.Join(writeErr, f.Close()); err != nil {
		return err
	}
	return check(f.Name())
}

func resolveSymlinkTarget(path string) (string, error) {
	if resolved, err := filepath.EvalSymlinks(path); err == nil {
		return filepath.Abs(resolved)
	}
	cur := path
	for range 16 {
		info, err := os.Lstat(cur)
		if os.IsNotExist(err) {
			return filepath.Abs(cur)
		}
		if err != nil {
			return "", err
		}
		if info.Mode()&os.ModeSymlink == 0 {
			return filepath.Abs(cur)
		}
		target, err := os.Readlink(cur)
		if err != nil {
			return "", err
		}
		if !filepath.IsAbs(target) {
			target = filepath.Join(filepath.Dir(cur), target)
		}
		cur = target
	}
	return "", fmt.Errorf("too many symlinks resolving %s", path)
}

func updateKeymap(path string, allowMissing bool, render keymapEdit, validate func([]byte) error, activate, check func() error) error {
	resolved, err := resolveSymlinkTarget(path)
	if err != nil {
		return err
	}
	path = resolved
	if _, err := os.Stat(path); os.IsNotExist(err) && !allowMissing {
		return err
	}
	dir := filepath.Dir(path)
	if err = os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	// A missing destination under a symlinked ancestor (notably /var on
	// macOS) must have the same receipt path before and after first apply.
	dir, err = filepath.EvalSymlinks(dir)
	if err != nil {
		return err
	}
	path = filepath.Join(dir, filepath.Base(path))
	return locked(filepath.Join(dir, ".ax-bindings.lock"), func() error {
		raw, err := os.ReadFile(path)
		missing := os.IsNotExist(err)
		if err != nil && !(missing && allowMissing) {
			return err
		}
		recordPath := filepath.Join(historyDir(), "installed-"+digest(path)+".json")
		var record receipt
		if err := axdir.ReadJSON(recordPath, &record); err != nil && !os.IsNotExist(err) {
			return err
		}
		if record.After != "" {
			switch digest(string(raw)) {
			case record.After:
				record.Owned = record.Pending
			case record.Before:
			default:
				return errors.New("destination changed during an interrupted AgentSwitch keymap update; inspect the config and its AgentSwitch backup")
			}
		}
		next, owned, err := render(raw, record.Owned)
		if err != nil {
			return err
		}
		if validate != nil {
			if err := validate(next); err != nil {
				return err
			}
		}
		expect := func(want []byte, absent bool) error {
			found, err := os.ReadFile(path)
			if os.IsNotExist(err) && absent || err == nil && !absent && bytes.Equal(found, want) {
				return nil
			}
			return errors.Join(errors.New("destination keymap changed during apply"), err)
		}
		if err := expect(raw, missing); err != nil {
			return err
		}
		apply := func() error {
			if activate != nil {
				if err := activate(); err != nil {
					return err
				}
			}
			if check != nil {
				return check()
			}
			return nil
		}
		if bytes.Equal(raw, next) {
			if err := apply(); err != nil {
				return err
			}
			if record.After != "" || (len(owned) != 0 || len(record.Owned) != 0) && !sameValue(owned, record.Owned) {
				return axdir.WriteJSON(recordPath, receipt{Owned: owned})
			}
			return nil
		}
		mode := os.FileMode(0600)
		if !missing {
			stat, err := os.Stat(path)
			if err != nil {
				return err
			}
			mode = stat.Mode().Perm()
			if err := axdir.WriteFileExclusive(path+".before-ax", raw, 0600); err != nil && !os.IsExist(err) {
				return err
			}
		}
		if err := axdir.WriteJSON(recordPath, receipt{Owned: record.Owned, Pending: owned, Before: digest(string(raw)), After: digest(string(next))}); err != nil {
			return err
		}
		if err := axdir.WriteFileAtomic(path, next, mode); err != nil {
			return errors.Join(err, axdir.WriteJSON(recordPath, receipt{Owned: record.Owned}))
		}
		if err := apply(); err != nil {
			if changed := expect(next, false); changed != nil {
				return errors.Join(err, changed)
			}
			var undo error
			if missing {
				undo = os.Remove(path)
			} else {
				undo = axdir.WriteFileAtomic(path, raw, mode)
			}
			if undo == nil {
				undo = axdir.WriteJSON(recordPath, receipt{Owned: record.Owned})
				if activate != nil {
					undo = errors.Join(undo, activate())
				}
			}
			return errors.Join(err, undo)
		}
		return axdir.WriteJSON(recordPath, receipt{Owned: owned})
	})
}
