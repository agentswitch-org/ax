package muxkeys

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"

	"github.com/BurntSushi/toml"
	"github.com/agentswitch-org/ax/internal/axdir"
	"github.com/agentswitch-org/ax/internal/config"
)

func HistoryEnabled() (bool, error) {
	var value struct {
		Enabled *bool `toml:"mux_binding_history"`
	}
	_, err := toml.DecodeFile(config.Path(), &value)
	if os.IsNotExist(err) {
		return true, nil
	}
	return value.Enabled == nil || *value.Enabled, err
}

func SetEnabled(enabled bool) error {
	path := config.Path()
	if real, err := filepath.EvalSymlinks(path); err == nil {
		path = real
	} else if !os.IsNotExist(err) {
		return err
	}
	err := locked(filepath.Join(historyDir(), "settings.lock"), func() error {
		data, err := os.ReadFile(path)
		if err != nil && !os.IsNotExist(err) {
			return err
		}
		var before map[string]any
		if _, err := toml.Decode(string(data), &before); err != nil {
			return err
		}
		value := strconv.FormatBool(enabled)
		if _, found := before["mux_binding_history"]; found {
			re := regexp.MustCompile(`(?m)^([ \t]*(?:mux_binding_history|"mux_binding_history"|'mux_binding_history')[ \t]*=[ \t]*)(?:true|false)([ \t]*(?:#[^\n]*)?\r?)$`)
			loc := re.FindSubmatchIndex(data)
			if loc == nil {
				return errors.New("edit mux_binding_history in the AX configuration")
			}
			data = bytes.Join([][]byte{data[:loc[3]], []byte(value), data[loc[4]:]}, nil)
		} else {
			data = append([]byte("mux_binding_history = "+value+"\n"), data...)
		}
		var after struct {
			Value *bool `toml:"mux_binding_history"`
		}
		if _, err := toml.Decode(string(data), &after); err != nil || after.Value == nil || *after.Value != enabled {
			return fmt.Errorf("cannot update mux_binding_history in %s", path)
		}
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			return err
		}
		mode := os.FileMode(0600)
		if info, err := os.Stat(path); err == nil {
			mode = info.Mode().Perm()
		}
		return axdir.WriteFileAtomic(path, data, mode)
	})
	if err != nil {
		return err
	}
	return Sync(enabled)
}
