//go:build !linux && !darwin

package live

func processArgv(int) []string { return nil }
