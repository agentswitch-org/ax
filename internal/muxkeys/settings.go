package muxkeys

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"

	"github.com/BurntSushi/toml"
	"github.com/agentswitch-org/ax/internal/axdir"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/pelletier/go-toml/v2/unstable/edit"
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
	path, err := resolveSymlinkTarget(config.Path())
	if err != nil {
		return err
	}
	err = locked(filepath.Join(historyDir(), "settings.lock"), func() error {
		data, err := os.ReadFile(path)
		if err != nil && !os.IsNotExist(err) {
			return err
		}
		var before map[string]any
		if _, err := toml.Decode(string(data), &before); err != nil {
			return err
		}
		if _, found := before["mux_binding_history"]; found {
			doc, err := edit.Parse(data)
			if err != nil {
				return err
			}
			if err := doc.Set([]string{"mux_binding_history"}, enabled); err != nil {
				return err
			}
			data = doc.Bytes()
		} else {
			data = append([]byte("mux_binding_history = "+strconv.FormatBool(enabled)+"\n"), data...)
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
