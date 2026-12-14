//go:build windows

package mux

import "io/fs"

func ownedByCurrentUser(_ fs.FileInfo) bool {
	return true
}
