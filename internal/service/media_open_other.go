//go:build !unix

package service

import "os"

func openConfinedFile(root *os.Root, rel string) (*os.File, error) {
	return root.Open(rel)
}
