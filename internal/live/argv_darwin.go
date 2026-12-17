package live

import (
	"bytes"
	"encoding/binary"
	"golang.org/x/sys/unix"
)

func processArgv(pid int) []string {
	b, err := unix.SysctlRaw("kern.procargs2", pid)
	if err != nil || len(b) < 5 {
		return nil
	}
	n := int(binary.NativeEndian.Uint32(b))
	if n == 0 || n > 4096 {
		return nil
	}
	b = b[4:]
	end := bytes.IndexByte(b, 0)
	if end < 0 {
		return nil
	}
	return nulArgs(bytes.TrimLeft(b[end:], "\x00"), n)
}

func processExePath(pid int) string {
	b, err := unix.SysctlRaw("kern.procargs2", pid)
	if err != nil || len(b) < 5 {
		return ""
	}
	b = b[4:]
	end := bytes.IndexByte(b, 0)
	if end <= 0 {
		return ""
	}
	return string(b[:end])
}
