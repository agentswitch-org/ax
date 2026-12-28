//go:build !linux && !(darwin && (arm64 || amd64))

package live

func batchOpenFiles([]int) map[int]ProcOpenFiles { return nil }

func ownerFiles(int, string, func(string) bool) ([]string, bool) { return nil, false }
