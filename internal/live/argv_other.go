//go:build !linux && !darwin

package live

func processArgv(int) []string { return nil }

func processExePath(int) string { return "" }
