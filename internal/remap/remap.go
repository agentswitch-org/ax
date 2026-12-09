package remap

import (
	"errors"
	"os"

	"github.com/agentswitch-org/ax/internal/axdir"
)

func path() string {
	return axdir.StatePath("dirmap.json")
}

func Load() (map[string]string, error) {
	m := map[string]string{}
	if err := axdir.ReadJSON(path(), &m); err != nil && !os.IsNotExist(err) {
		return nil, err
	}
	if m == nil {
		return nil, errors.New("directory map must be a JSON object")
	}
	return m, nil
}

func Add(old, new string) error {
	if old == "" || old == new {
		return nil
	}
	axdir.State()
	lock, err := os.OpenFile(path()+".lock", os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	defer lock.Close()
	if err := axdir.Lock(lock, true); err != nil {
		return err
	}
	m, err := Load()
	if err != nil {
		return err
	}
	for k, v := range m {
		if v == old {
			m[k] = new
		}
	}
	m[old] = new
	return axdir.WriteJSON(path(), m)
}
