//go:build darwin && (arm64 || amd64)

package live

import (
	"bytes"
	"encoding/binary"
	"math"
	"runtime"
	"unsafe"

	"golang.org/x/sys/unix"
)

//go:cgo_import_dynamic libc_proc_info __proc_info "/usr/lib/libSystem.B.dylib"

var libc_proc_info_trampoline_addr uintptr

//go:linkname darwinSyscall6 syscall.syscall6
func darwinSyscall6(fn, a1, a2, a3, a4, a5, a6 uintptr) (r1, r2 uintptr, err unix.Errno)

// Darwin <sys/proc_info.h> ABI constants verified for both darwin/arm64 and darwin/amd64.
const (
	darwinProcInfoCallPIDInfo   = 2 // PROC_INFO_CALL_PIDINFO
	darwinProcInfoCallPIDFDInfo = 3 // PROC_INFO_CALL_PIDFDINFO

	darwinProcPIDListFDs        = 1 // PROC_PIDLISTFDS
	darwinProcPIDTBSDInfo       = 3 // PROC_PIDTBSDINFO
	darwinProcPIDFDVnodePathInf = 2 // PROC_PIDFDVNODEPATHINFO

	darwinProxFDTypeVnode = 1 // PROX_FDTYPE_VNODE

	darwinProcFlagInExit = 0x4 // PROC_FLAG_INEXIT

	darwinProcBSDInfoSize       = 136 // sizeof(struct proc_bsdinfo)
	darwinProcFDInfoSize        = 8   // sizeof(struct proc_fdinfo)
	darwinVnodeFDInfoWithPathSz = 1200
	darwinVnodeFDInfoTypeOffset = 16  // offsetof(struct vnode_fdinfowithpath, pfi.fi_type)
	darwinVnodeFDInfoPathOffset = 176 // offsetof(struct vnode_fdinfowithpath, pvip.vip_path)

	darwinBSDInfoFlagsOffset     = 0
	darwinBSDInfoStatusOffset    = 4
	darwinBSDInfoPIDOffset       = 12
	darwinBSDInfoCommOffset      = 48
	darwinBSDInfoCommLen         = 16 // MAXCOMLEN
	darwinBSDInfoNameOffset      = 64
	darwinBSDInfoNameLen         = 32 // 2 * MAXCOMLEN
	darwinBSDInfoNFilesOffset    = 96
	darwinBSDInfoStartSecOffset  = 120
	darwinBSDInfoStartUsecOffset = 128

	darwinMaxFDSlots     = 262144 // 2 MiB upper bound for PROC_PIDLISTFDS buffer
	darwinMaxFDRetries   = 14
	darwinMaxEINTRRetry  = 4
	darwinMaxSnapshotTry = 8
)

type darwinProcFDInfo struct {
	FD     int32
	FDType uint32
}

type darwinBSDInfo struct {
	flags     uint32
	status    uint32
	pid       uint32
	nfiles    uint32
	startSec  uint64
	startUsec uint64
	comm      string
}

func (b darwinBSDInfo) isLive(pid int) bool {
	return pid > 0 &&
		int64(b.pid) == int64(pid) &&
		b.status != darwinProcZombie &&
		b.flags&darwinProcFlagInExit == 0 &&
		(b.startSec != 0 || b.startUsec != 0)
}

func (b darwinBSDInfo) sameGeneration(other darwinBSDInfo) bool {
	return b.pid == other.pid &&
		b.startSec == other.startSec &&
		b.startUsec == other.startUsec
}

func (b darwinBSDInfo) sameProcess(other darwinBSDInfo) bool {
	return b.sameGeneration(other) && b.comm == other.comm
}

type darwinInspectStatus int

const (
	darwinInspectOK darwinInspectStatus = iota
	darwinInspectGone
	darwinInspectCommMismatch
	darwinInspectFailed
)

func darwinProcInfo(callnum, pid, flavor uint32, arg uint64, buf unsafe.Pointer, bufSize int) (int, unix.Errno) {
	if bufSize < 0 || bufSize > math.MaxInt32 {
		return -1, unix.EINVAL
	}
	for range darwinMaxEINTRRetry {
		r1, _, errno := darwinSyscall6(
			libc_proc_info_trampoline_addr,
			uintptr(callnum),
			uintptr(int32(pid)),
			uintptr(flavor),
			uintptr(arg),
			uintptr(buf),
			uintptr(int32(bufSize)),
		)
		if errno == unix.EINTR {
			continue
		}
		if errno != 0 {
			return -1, errno
		}
		n := int(int32(r1))
		if n < 0 {
			return -1, unix.EINVAL
		}
		return n, 0
	}
	return -1, unix.EINTR
}

func cStringBytes(b []byte) string {
	if i := bytes.IndexByte(b, 0); i >= 0 {
		return string(b[:i])
	}
	return string(b)
}

func darwinReadBSDInfo(pid int) (darwinBSDInfo, darwinInspectStatus) {
	if pid <= 0 || pid > math.MaxInt32 {
		return darwinBSDInfo{}, darwinInspectGone
	}
	var raw [darwinProcBSDInfoSize]byte
	n, errno := darwinProcInfo(
		darwinProcInfoCallPIDInfo,
		uint32(pid),
		darwinProcPIDTBSDInfo,
		0,
		unsafe.Pointer(&raw[0]),
		len(raw),
	)
	runtime.KeepAlive(&raw)
	if errno == unix.ESRCH {
		return darwinBSDInfo{}, darwinInspectGone
	}
	if errno != 0 || n != darwinProcBSDInfoSize {
		return darwinBSDInfo{}, darwinInspectFailed
	}
	info := darwinBSDInfo{
		flags:     binary.NativeEndian.Uint32(raw[darwinBSDInfoFlagsOffset:]),
		status:    binary.NativeEndian.Uint32(raw[darwinBSDInfoStatusOffset:]),
		pid:       binary.NativeEndian.Uint32(raw[darwinBSDInfoPIDOffset:]),
		nfiles:    binary.NativeEndian.Uint32(raw[darwinBSDInfoNFilesOffset:]),
		startSec:  binary.NativeEndian.Uint64(raw[darwinBSDInfoStartSecOffset:]),
		startUsec: binary.NativeEndian.Uint64(raw[darwinBSDInfoStartUsecOffset:]),
		comm:      cStringBytes(raw[darwinBSDInfoNameOffset : darwinBSDInfoNameOffset+darwinBSDInfoNameLen]),
	}
	if info.comm == "" {
		info.comm = cStringBytes(raw[darwinBSDInfoCommOffset : darwinBSDInfoCommOffset+darwinBSDInfoCommLen])
	}
	if !info.isLive(pid) {
		return darwinBSDInfo{}, darwinInspectGone
	}
	return info, darwinInspectOK
}

func darwinListFDs(pid int, nfilesHint uint32, scratch []darwinProcFDInfo) ([]darwinProcFDInfo, darwinInspectStatus) {
	slots := max(int(nfilesHint)+32, 64)
	if slots > darwinMaxFDSlots {
		slots = darwinMaxFDSlots
	}
	for range darwinMaxFDRetries {
		var buf []darwinProcFDInfo
		if slots <= len(scratch) {
			buf = scratch[:slots]
		} else {
			buf = make([]darwinProcFDInfo, slots)
		}
		bufBytes := len(buf) * darwinProcFDInfoSize
		n, errno := darwinProcInfo(
			darwinProcInfoCallPIDInfo,
			uint32(pid),
			darwinProcPIDListFDs,
			0,
			unsafe.Pointer(&buf[0]),
			bufBytes,
		)
		runtime.KeepAlive(buf)
		if errno == unix.ESRCH {
			return nil, darwinInspectGone
		}
		if errno != 0 || n > bufBytes || n%darwinProcFDInfoSize != 0 {
			return nil, darwinInspectFailed
		}
		count := n / darwinProcFDInfoSize
		// Require at least one unused slot so a filled buffer can never hide
		// truncated trailing descriptors.
		if count < len(buf) {
			return buf[:count], darwinInspectOK
		}
		if slots >= darwinMaxFDSlots {
			return nil, darwinInspectFailed
		}
		slots = min(slots*2, darwinMaxFDSlots)
	}
	return nil, darwinInspectFailed
}

func darwinInspectPID(pid int, expectedComm string, relevant func(string) bool, fdScratch []darwinProcFDInfo) (ProcOpenFiles, darwinInspectStatus) {
	before, status := darwinReadBSDInfo(pid)
	if status != darwinInspectOK {
		return ProcOpenFiles{}, status
	}
	if expectedComm != "" && before.comm != expectedComm {
		return ProcOpenFiles{}, darwinInspectCommMismatch
	}

	var vnodeBuf [darwinVnodeFDInfoWithPathSz]byte
	for attempt := range darwinMaxSnapshotTry {
		fds, fdStatus := darwinListFDs(pid, before.nfiles, fdScratch)
		if fdStatus != darwinInspectOK {
			return ProcOpenFiles{}, fdStatus
		}

		var files []string
		fdChanged := false
		for _, fd := range fds {
			if fd.FDType != darwinProxFDTypeVnode || fd.FD < 0 {
				continue
			}
			n, errno := darwinProcInfo(
				darwinProcInfoCallPIDFDInfo,
				uint32(pid),
				darwinProcPIDFDVnodePathInf,
				uint64(fd.FD),
				unsafe.Pointer(&vnodeBuf[0]),
				len(vnodeBuf),
			)
			runtime.KeepAlive(&vnodeBuf)
			switch errno {
			case 0:
			case unix.ESRCH:
				return ProcOpenFiles{}, darwinInspectGone
			case unix.EBADF, unix.ENOENT:
				// Descriptor closed, replaced by a non-vnode, or vanished mid-scan.
				fdChanged = true
				continue
			default:
				// Permission failure (EPERM/EACCES), ENOMEM, ENOSPC, etc.: fail closed.
				return ProcOpenFiles{}, darwinInspectFailed
			}
			if n != darwinVnodeFDInfoWithPathSz {
				return ProcOpenFiles{}, darwinInspectFailed
			}
			if int32(binary.NativeEndian.Uint32(vnodeBuf[darwinVnodeFDInfoTypeOffset:])) != darwinProxFDTypeVnode {
				fdChanged = true
				continue
			}
			pathBytes := vnodeBuf[darwinVnodeFDInfoPathOffset:]
			nul := bytes.IndexByte(pathBytes, 0)
			if nul < 0 {
				// Unterminated path buffer: treat as truncation failure.
				return ProcOpenFiles{}, darwinInspectFailed
			}
			if nul == 0 {
				continue
			}
			path := string(pathBytes[:nul])
			if relevant == nil || relevant(path) {
				files = append(files, path)
			}
		}

		after, afterStatus := darwinReadBSDInfo(pid)
		if afterStatus != darwinInspectOK {
			return ProcOpenFiles{}, afterStatus
		}
		if !before.sameProcess(after) {
			if !before.sameGeneration(after) {
				return ProcOpenFiles{}, darwinInspectFailed
			}
			if expectedComm != "" && after.comm != expectedComm {
				return ProcOpenFiles{}, darwinInspectCommMismatch
			}
			// Same live process generation completed an in-place exec; discard
			// the straddling FD list and retry against the post-exec image.
			before = after
			continue
		}
		if !fdChanged {
			return ProcOpenFiles{Comm: before.comm, Files: files}, darwinInspectOK
		}
		if attempt+1 < darwinMaxSnapshotTry {
			before.nfiles = after.nfiles
		}
	}
	return ProcOpenFiles{}, darwinInspectFailed
}

func batchOpenFiles(uniq []int) map[int]ProcOpenFiles {
	out := make(map[int]ProcOpenFiles, len(uniq))
	var scratch [256]darwinProcFDInfo
	for _, pid := range uniq {
		if proc, status := darwinInspectPID(pid, "", nil, scratch[:]); status == darwinInspectOK {
			out[pid] = proc
		}
	}
	return out
}

func ownerFiles(pid int, binary string, relevant func(string) bool) ([]string, bool) {
	var scratch [256]darwinProcFDInfo
	proc, status := darwinInspectPID(pid, binary, relevant, scratch[:])
	switch status {
	case darwinInspectOK:
		return proc.Files, true
	case darwinInspectGone, darwinInspectCommMismatch:
		return nil, true
	default:
		return nil, false
	}
}
