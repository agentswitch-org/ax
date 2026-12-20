package remap

import (
	"errors"
	"os"

	"github.com/agentswitch-org/ax/internal/axdir"
)

var errEmptyDestination = errors.New("directory map destination must not be empty")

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
	for _, dst := range m {
		if dst == "" {
			return nil, errEmptyDestination
		}
	}
	return m, nil
}

func Add(old, new string) error {
	if old == "" || old == new {
		return nil
	}
	if new == "" {
		return errEmptyDestination
	}
	axdir.State()
	return axdir.WithLock(path()+".lock", func() error {
		m, err := Load()
		if err != nil {
			return err
		}
		for k, v := range m {
			if v == old {
				if k == new {
					delete(m, k)
				} else {
					m[k] = new
				}
			}
		}
		m[old] = new
		return axdir.WriteJSON(path(), m)
	})
}
