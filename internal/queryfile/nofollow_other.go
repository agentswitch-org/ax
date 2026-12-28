//go:build !unix

package queryfile

import "os"

const openNoFollowFlag = 0

func isNoFollowErr(error) bool { return false }

func syncDir(*os.Root) {}
