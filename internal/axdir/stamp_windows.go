package axdir

import (
	"encoding/binary"
	"os"
	"runtime"
	"time"

	"golang.org/x/sys/windows"
)

const subsecStampSlack = 50 * time.Millisecond

func StatPath(path string) (FileStamp, error) {
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return FileStamp{}, &os.PathError{Op: "stat", Path: path, Err: err}
	}
	// Require read access even on a cache hit, but don't block atomic replacement.
	const share = windows.FILE_SHARE_READ | windows.FILE_SHARE_WRITE | windows.FILE_SHARE_DELETE
	h, err := windows.CreateFile(name, windows.GENERIC_READ, share, nil, windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
	if err != nil {
		return FileStamp{}, &os.PathError{Op: "open", Path: path, Err: err}
	}
	defer windows.CloseHandle(h)
	return stampHandle(h)
}

func StatOpenFile(f *os.File) (FileStamp, error) {
	st, err := stampHandle(windows.Handle(f.Fd()))
	runtime.KeepAlive(f)
	return st, err
}

func stampHandle(h windows.Handle) (FileStamp, error) {
	var info windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(h, &info); err != nil {
		return FileStamp{}, err
	}
	mt := time.Unix(0, info.LastWriteTime.Nanoseconds())
	isDir := info.FileAttributes&windows.FILE_ATTRIBUTE_DIRECTORY != 0
	st := FileStamp{
		Dev:       uint64(info.VolumeSerialNumber),
		Ino:       uint64(info.FileIndexHigh)<<32 | uint64(info.FileIndexLow),
		Size:      int64(info.FileSizeHigh)<<32 | int64(info.FileSizeLow),
		MTimeSec:  mt.Unix(),
		MTimeNsec: int64(mt.Nanosecond()),
		IsDir:     isDir,
		IsReg:     !isDir && info.FileAttributes&windows.FILE_ATTRIBUTE_DEVICE == 0,
		Valid:     true,
	}
	// FILE_BASIC_INFO's fourth LARGE_INTEGER is ChangeTime, not CreationTime.
	// Filesystems without it must revalidate content instead of trusting mtime.
	var basic [40]byte
	if windows.GetFileInformationByHandleEx(h, windows.FileBasicInfo, &basic[0], uint32(len(basic))) == nil {
		if ticks := binary.LittleEndian.Uint64(basic[24:32]); ticks != 0 {
			ft := windows.Filetime{LowDateTime: uint32(ticks), HighDateTime: uint32(ticks >> 32)}
			ct := time.Unix(0, ft.Nanoseconds())
			st.CTimeSec, st.CTimeNsec, st.HasCTime = ct.Unix(), int64(ct.Nanosecond()), true
		}
	}
	return st, nil
}
