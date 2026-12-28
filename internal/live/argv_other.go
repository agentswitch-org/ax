//go:build !linux && !darwin

package live

import "errors"

func processArgv(int) []string { return nil }

func processExePath(int) string { return "" }

func processExePathErr(int) (string, error) { return "", errors.ErrUnsupported }

func processImage(int) (string, []string, error) { return "", nil, errors.ErrUnsupported }
